// Package krun runs a krun isolation's VM: libkrun, loaded at run time,
// on Apple's Hypervisor framework, one VM to a process (`psps krun run`),
// with its network in that process too: a user-mode stack that reaches the
// internet the way any program on the Mac does, and never the Mac itself
// or its LAN while the fence is on.
package krun

// Config is one VM, as `psps krun run` reads it from its directory.
type Config struct {
	CPUs      int `json:"cpus"`
	MemoryMiB int `json:"memory_mib"`
	// Root is a directory shared with the VM as its root (an image build),
	// or "" for a root on the first of Disks, which libkrun's init mounts.
	Root  string  `json:"root,omitempty"`
	Disks []Disk  `json:"disks"`
	Share []Share `json:"shares,omitempty"`
	// Exec is the VM's main process, a path in it, with its arguments and
	// environment.
	Exec string   `json:"exec"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
	// ExecSocket is the Unix socket on the Mac psps reaches the VM's
	// command server through (vmexec.Port); "" is none.
	ExecSocket string `json:"exec_socket,omitempty"`
	// Console is where the VM's console goes; "" is this process's own
	// stdout.
	Console  string `json:"console,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	// Fence keeps the VM off the Mac and its LAN. DNS are the
	// nameservers the VM's resolver (the gateway) asks; none is the Mac's.
	Fence bool     `json:"fence"`
	DNS   []string `json:"dns,omitempty"`
}

// Disk is a raw disk image; the first is /dev/vda in the VM, and so on.
type Disk struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Share is a directory of the Mac's, mounted in the VM by its tag.
type Share struct {
	Tag      string `json:"tag"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
	// AsCaller shows each file as owned by whoever in the VM asks, and
	// keeps its permission bits in the Mac's file itself, as Apple's
	// container does: an agent, whose uid is not the Mac user's, then
	// reads and (unless ReadOnly) writes it. Without it, the Mac's owner
	// (501) is enforced against the VM's users, and permission changes
	// made in the VM are kept in extended attributes. libkrun's
	// KRUN_SEMANTICS_LINUX_SIMPLIFIED, or LINUX_COMPLETE.
	AsCaller bool `json:"as_caller,omitempty"`
}

// The VM's network, as the user-mode stack gives it.
const (
	Subnet    = "192.168.127.0/24"
	GatewayIP = "192.168.127.1"
	GuestIP   = "192.168.127.2"
	GuestMAC  = "5a:94:ef:e4:0c:ee"
)

// ConfigFile is the config's name in a VM's directory.
const ConfigFile = "config.json"
