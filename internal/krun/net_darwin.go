package krun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/containers/gvisor-tap-vsock/pkg/services/dhcp"
	"github.com/containers/gvisor-tap-vsock/pkg/services/dns"
	"github.com/containers/gvisor-tap-vsock/pkg/services/forwarder"
	"github.com/containers/gvisor-tap-vsock/pkg/tap"
	"github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/hongzio/psps/internal/pf"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// fence says whether the VM may reach an address: with the fence on,
// never the Mac's own addresses nor any range that is not the internet,
// as pf's fence for a container (pf.Fenced).
type fence struct {
	on   bool
	host atomic.Pointer[map[netip.Addr]bool]
}

func newFence(on bool) *fence {
	f := &fence{on: on}
	empty := map[netip.Addr]bool{}
	f.host.Store(&empty)
	if on {
		f.refresh()
		go func() {
			for range time.Tick(5 * time.Second) {
				f.refresh()
			}
		}()
	}
	return f
}

// refresh reads the Mac's addresses again: a public address it holds is
// the Mac too.
func (f *fence) refresh() {
	addrs, err := pf.SystemAddrs()
	if err != nil {
		return
	}
	m := map[netip.Addr]bool{}
	for _, a := range addrs {
		m[a.Prefix.Addr().Unmap()] = true
	}
	f.host.Store(&m)
}

func (f *fence) allows(a tcpip.Address) bool {
	if !f.on {
		return true
	}
	ip, ok := netip.AddrFromSlice(a.AsSlice())
	if !ok {
		return false
	}
	ip = ip.Unmap()
	return !pf.Fenced(ip) && !(*f.host.Load())[ip]
}

// startNetwork starts the VM's network and returns the socket libkrun is
// to send the VM's frames on: one end of a datagram socket pair, the other
// end the user-mode stack's.
func startNetwork(ctx context.Context, cfg Config) (int, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return -1, err
	}
	for _, fd := range fds {
		// A datagram is one frame; with offloads one can be 64K.
		syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, 1<<20)
		syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)
	}
	f := os.NewFile(uintptr(fds[1]), "net")
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		syscall.Close(fds[0])
		return -1, err
	}

	conf := &types.Configuration{
		MTU:               1500,
		Subnet:            Subnet,
		GatewayIP:         GatewayIP,
		GatewayMacAddress: "5a:94:ef:e4:0c:dd",
		DHCPStaticLeases:  map[string]string{GuestIP: GuestMAC},
		Protocol:          types.VfkitProtocol,
	}
	pool, err := tap.NewIPPool(conf.Subnet)
	if err != nil {
		return -1, err
	}
	pool.Reserve(conf.GatewayIP, conf.GatewayMacAddress)
	pool.Reserve(GuestIP, GuestMAC)
	ep, err := tap.NewLinkEndpoint(false, uint32(conf.MTU), conf.GatewayMacAddress, conf.GatewayIP, nil)
	if err != nil {
		return -1, err
	}
	sw := tap.NewSwitch(false)
	ep.Connect(sw)
	sw.Connect(ep)

	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	if err := s.CreateNIC(1, ep); err != nil {
		return -1, errors.New(err.String())
	}
	gw := tcpip.AddrFrom4(netip.MustParseAddr(GatewayIP).As4())
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: gw.WithPrefix()}, stack.AddressProperties{}); err != nil {
		return -1, errors.New(err.String())
	}
	s.SetSpoofing(1, true)
	s.SetPromiscuousMode(1, true)
	sub := netip.MustParsePrefix(Subnet)
	subnet, _ := tcpip.NewSubnet(tcpip.AddrFrom4(sub.Addr().As4()), tcpip.MaskFromBytes(net.CIDRMask(sub.Bits(), 32)))
	s.SetRouteTable([]tcpip.Route{{Destination: subnet, NIC: 1}})

	fn := newFence(cfg.Fence)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpForwarder(s, fn).HandlePacket)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpForwarder(s, fn).HandlePacket)

	if err := serveDNS(s, gw, cfg.DNS); err != nil {
		return -1, err
	}
	dh, err := dhcp.New(conf, s, pool)
	if err != nil {
		return -1, err
	}
	go dh.Serve()
	go func() {
		if err := sw.Accept(ctx, conn, types.VfkitProtocol); err != nil && ctx.Err() == nil {
			log.Printf("psps krun: network: %v", err)
		}
	}()
	return fds[0], nil
}

const connectTimeout = 30 * time.Second

// tcpForwarder connects each connection the VM opens to where it was
// going, from the Mac, unless the fence keeps it from there: then the SYN
// goes unanswered, as pf's drop leaves it.
func tcpForwarder(s *stack.Stack, fn *fence) *tcp.Forwarder {
	return tcp.NewForwarder(s, 0, 256, func(r *tcp.ForwarderRequest) {
		id := r.ID()
		if !fn.allows(id.LocalAddress) {
			r.Complete(false)
			return
		}
		out, err := net.DialTimeout("tcp", net.JoinHostPort(id.LocalAddress.String(), strconv.Itoa(int(id.LocalPort))), connectTimeout)
		if err != nil {
			r.Complete(true)
			return
		}
		var wq waiter.Queue
		ep, terr := r.CreateEndpoint(&wq)
		r.Complete(false)
		if terr != nil {
			out.Close()
			return
		}
		in := gonet.NewTCPConn(&wq, ep)
		go relay(in, out)
	})
}

func relay(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	half := func(dst, src net.Conn) {
		defer wg.Done()
		io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		} else {
			dst.Close()
		}
	}
	go half(a, b)
	go half(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}

func udpForwarder(s *stack.Stack, fn *fence) *udp.Forwarder {
	return udp.NewForwarder(s, func(r *udp.ForwarderRequest) bool {
		id := r.ID()
		if id.LocalAddress == header.IPv4Broadcast || !fn.allows(id.LocalAddress) {
			return true
		}
		var wq waiter.Queue
		ep, terr := r.CreateEndpoint(&wq)
		if terr != nil {
			return false
		}
		target := net.JoinHostPort(id.LocalAddress.String(), strconv.Itoa(int(id.LocalPort)))
		p, err := forwarder.NewUDPProxy(&udpIdle{gonet.NewUDPConn(&wq, ep)}, func(net.Addr) (net.Conn, error) {
			return net.Dial("udp", target)
		})
		if err != nil {
			ep.Close()
			return true
		}
		go func() {
			p.Run()
			ep.Close()
		}()
		return true
	})
}

// udpIdle ends a UDP flow's proxy once it has been idle a while.
type udpIdle struct{ c *gonet.UDPConn }

func (u *udpIdle) ReadFrom(b []byte) (int, net.Addr, error) {
	u.c.SetReadDeadline(time.Now().Add(forwarder.UDPConnTrackTimeout))
	return u.c.ReadFrom(b)
}

func (u *udpIdle) WriteTo(b []byte, a net.Addr) (int, error) {
	u.c.SetReadDeadline(time.Now().Add(forwarder.UDPConnTrackTimeout))
	return u.c.WriteTo(b, a)
}

func (u *udpIdle) SetReadDeadline(t time.Time) error { return u.c.SetReadDeadline(t) }
func (u *udpIdle) Close() error                      { return u.c.Close() }

// serveDNS answers DNS on the gateway, asking the Mac's resolver, or the
// nameservers given.
func serveDNS(s *stack.Stack, gw tcpip.Address, upstream []string) error {
	addr := tcpip.FullAddress{NIC: 1, Addr: gw, Port: 53}
	uc, err := gonet.DialUDP(s, &addr, nil, ipv4.ProtocolNumber)
	if err != nil {
		return fmt.Errorf("dns: %w", err)
	}
	tl, err := gonet.ListenTCP(s, addr, ipv4.ProtocolNumber)
	if err != nil {
		return fmt.Errorf("dns: %w", err)
	}
	var srv *dns.Server
	if len(upstream) > 0 {
		var i atomic.Uint32
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			ns := upstream[int(i.Add(1))%len(upstream)]
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort(ns, "53"))
		}}
		srv, err = dns.NewWithUpstreamResolver(uc, tl, nil, r)
	} else {
		srv, err = dns.New(uc, tl, nil)
	}
	if err != nil {
		return err
	}
	go srv.Serve()
	go srv.ServeTCP()
	return nil
}
