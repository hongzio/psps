package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/client"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/isolation"
	"github.com/hongzio/psps/internal/paths"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/portproxy"
	"github.com/hongzio/psps/internal/services"
)

func isoCmd(p paths.Paths, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: psps iso create|ls|rename|set|upgrade|migrate|rm|env|login|logout|account|shell|verify|start|kill|services|expose|unexpose")
	}
	c, err := connect(p)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	fs := flag.NewFlagSet("iso "+args[0], flag.ExitOnError)
	switch args[0] {
	case "create":
		cpus := fs.Int("cpus", 0, "CPUs for the container (default: container's)")
		memory := fs.String("memory", "4G", "memory for the container")
		swap := fs.String("swap", "", "a swap file for the VM, like 8G (empty or 0: none)")
		disk := fs.String("disk", "", "the most its home and /tmp hold, like 100G (empty: no limit); krun only, and nothing is set aside for it")
		fence := fs.String("fence", "on", "on: agents start only behind a verified network fence; off: let it reach the Mac and LAN")
		runtime := fs.String("runtime", isolation.RuntimeKrun, "what runs the VM: krun (libkrun, run by psps; gives freed memory back to the Mac) or container (Apple's; install it yourself)")
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso create NAME [--runtime krun|container] [--cpus N] [--memory 4G] [--swap 8G] [--disk 100G] [--fence off]")
		}
		if *runtime == isolation.RuntimeContainer && isolation.FindContainer() == "" {
			fmt.Fprintln(os.Stderr, "warning: Apple's container is not installed, so a container isolation cannot run.")
			fmt.Fprintln(os.Stderr, "  install it:  brew install container && container system start")
			fmt.Fprintln(os.Stderr, "  or use krun, the default: psps iso create "+pos[0])
			return exitCode(1)
		}
		fmt.Println("creating isolation", pos[0], "(the first one builds the base image; that takes a few minutes)")
		iso, err := c.CreateIsolation(ctx, api.CreateIsolation{Name: pos[0], CPUs: *cpus, Memory: *memory, Swap: *swap, Disk: *disk, Fence: *fence, Runtime: *runtime})
		if err != nil {
			return err
		}
		if isolation.IsKrun(iso.Container) {
			fmt.Printf("isolation %s is up (krun VM %s, image %s)\n", iso.Name, iso.Container, iso.Image)
		} else {
			fmt.Printf("isolation %s is up (container %s, network %s, image %s)\n", iso.Name, iso.Container, iso.Network, iso.Image)
		}
		fmt.Printf("log the agents in:  psps iso login %s claude   /   psps iso login %s codex\n", iso.Name, iso.Name)
		if v, err := c.Isolation(ctx, iso.Name); err == nil && v.FenceState != "verified" && v.FenceState != "off" {
			fmt.Println("network fence:", v.FenceState)
		}
		return nil

	case "ls":
		isos, err := c.Isolations(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATE\tRUNTIME\tFENCE\tPROXIES\tSIZE\tDISK\tCONTAINER\tIMAGE\tENV")
		short := func(s string) string {
			if r := []rune(s); len(r) > 60 {
				return string(r[:59]) + "…"
			}
			return orDash(s)
		}
		for _, iso := range isos {
			state := iso.State
			if iso.Health != "" {
				state = iso.Health + " (" + iso.HealthDetail + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", iso.Name, state, orDash(iso.Runtime), short(iso.FenceState), short(iso.Proxies), size(iso.CPUs, iso.Memory, iso.Swap, iso.Disk), diskUse(iso), iso.Container, iso.Image, strings.Join(iso.EnvKeys, ","))
		}
		return tw.Flush()

	case "rename":
		pos := parse(fs, args[1:])
		if len(pos) != 2 {
			return errors.New("usage: psps iso rename NAME NEW-NAME")
		}
		iso, err := c.UpdateIsolation(ctx, pos[0], api.UpdateIsolation{Name: pos[1]})
		if err != nil {
			return err
		}
		fmt.Printf("isolation %s is now %s; nothing else changed, its agents included\n", pos[0], iso.Name)
		return nil

	case "set":
		cpus := fs.Int("cpus", 0, "CPUs for the VM (0: container's default)")
		memory := fs.String("memory", "", "memory for the VM, like 8G (empty: container's default)")
		swap := fs.String("swap", "", "a swap file for the VM, like 8G (empty or 0: none)")
		disk := fs.String("disk", "", "the most its home and /tmp hold, like 100G (empty or 0: no limit); krun only")
		pos := parse(fs, args[1:])
		var req api.UpdateIsolation
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "cpus":
				req.CPUs = cpus
			case "memory":
				req.Memory = memory
			case "swap":
				req.Swap = swap
			case "disk":
				req.Disk = disk
			}
		})
		if len(pos) != 1 || (req.CPUs == nil && req.Memory == nil && req.Swap == nil && req.Disk == nil) {
			return errors.New("usage: psps iso set NAME [--cpus N] [--memory 8G] [--swap 8G] [--disk 100G]   (a new size, the first swap or a new disk limit replaces the container: running agents restart; sessions and workspaces are kept. A later swap is turned on in the running VM)")
		}
		was, err := c.Isolation(ctx, pos[0])
		if err != nil {
			return err
		}
		if req.Disk != nil {
			fmt.Printf("setting %s's disk limit; its VM resizes its home before anything runs in it, which can take minutes\n", pos[0])
		}
		iso, err := c.UpdateIsolation(ctx, pos[0], req)
		if err != nil {
			return err
		}
		now := size(iso.CPUs, iso.Memory, iso.Swap, iso.Disk)
		if iso.CPUs != was.CPUs || iso.Memory != was.Memory || (was.Swap == "" && iso.Swap != "") || iso.Disk != was.Disk {
			fmt.Printf("isolation %s now has %s; sessions and workspaces were kept, running agents start again on their next message\n", iso.Name, now)
		} else {
			fmt.Printf("isolation %s now has %s; the running VM has it already, and its agents carry on\n", iso.Name, now)
		}
		if iso.Disk != was.Disk && iso.DiskSize > 0 {
			fmt.Printf("its home and /tmp hold %s of %s\n", gib(iso.DiskUsed), gib(iso.DiskSize))
		}
		return nil

	case "upgrade":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso upgrade NAME")
		}
		iso, err := c.UpgradeIsolation(ctx, pos[0])
		if err != nil {
			return err
		}
		fmt.Printf("isolation %s now runs %s; sessions and workspaces were kept\n", iso.Name, iso.Image)
		return nil

	case "migrate":
		rt := fs.String("runtime", isolation.RuntimeKrun, "the runtime to move to: krun")
		purge := fs.Bool("purge", false, "once it runs in krun, delete its container volumes too")
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso migrate NAME [--runtime krun] [--purge]")
		}
		was, err := c.Isolation(ctx, pos[0])
		if err != nil {
			return err
		}
		fmt.Printf("moving isolation %s from %s to %s; its agents stop until it is up (a new krun image takes a few minutes)\n", was.Name, was.Container, *rt)
		iso, err := c.MigrateIsolation(ctx, pos[0], api.MigrateIsolation{Runtime: *rt, Purge: *purge})
		if err != nil {
			return err
		}
		fmt.Printf("isolation %s now runs in krun (VM %s, image %s); sessions and workspaces were kept, running agents start again on their next message\n", iso.Name, iso.Container, iso.Image)
		if !*purge {
			fmt.Printf("its container volumes %s-home and %s-state are kept; `container volume rm` them once you no longer need them\n", was.Container, was.Container)
		}
		return nil

	case "rm":
		purge := fs.Bool("purge", false, "also delete the volumes: every session and workspace in it")
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso rm NAME [--purge]")
		}
		iso, err := c.Isolation(ctx, pos[0])
		if err != nil {
			return err
		}
		if err := c.DeleteIsolation(ctx, pos[0], *purge); err != nil {
			return err
		}
		if !*purge {
			// Nothing will use them again: a new isolation gets volumes
			// named after its own ID.
			home, state := isolation.HomeVolume(iso.Container), isolation.StateVolume(iso.Container)
			fmt.Printf("deleted %s; its volumes are kept: %s, %s\nremove them with  container volume rm %s %s\n", iso.Name, home, state, home, state)
		}
		return nil

	case "env":
		pos := parse(fs, args[1:])
		if len(pos) < 2 {
			return errors.New("usage: psps iso env NAME KEY=VALUE... (KEY= removes)")
		}
		set := api.SetEnv{}
		for _, kv := range pos[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("%q is not KEY=VALUE", kv)
			}
			if v == "" {
				set[k] = nil
			} else {
				v := v
				set[k] = &v
			}
		}
		if err := c.SetEnv(ctx, pos[0], set); err != nil {
			return err
		}
		fmt.Println("saved; agents pick it up the next time their process starts")
		return nil

	case "verify":
		asJSON := fs.Bool("json", false, "print the checks as JSON")
		names := parse(fs, args[1:])
		if len(names) == 0 {
			isos, err := c.Isolations(ctx)
			if err != nil {
				return err
			}
			for _, iso := range isos {
				names = append(names, iso.Name)
			}
			if len(names) == 0 {
				return errors.New("no isolations to verify; create one with `psps iso create NAME`")
			}
		}
		var reports []api.Verify
		for _, n := range names {
			if !*asJSON {
				fmt.Fprintf(os.Stderr, "measuring %s…\n", n)
			}
			v, err := c.Verify(ctx, n)
			if err != nil {
				return err
			}
			reports = append(reports, v)
		}
		code := renderVerify(os.Stdout, reports, *asJSON)
		if code != api.VerifyOK {
			return exitCode(code)
		}
		return nil

	case "start":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso start NAME")
		}
		if err := c.StartIsolation(ctx, pos[0]); err != nil {
			return err
		}
		fmt.Printf("%s is up\n", pos[0])
		return nil

	case "kill":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso kill NAME")
		}
		v, err := c.KillIsolation(ctx, pos[0])
		if err != nil {
			return err
		}
		if len(v.Processes) == 0 {
			fmt.Printf("%s was not running\n", pos[0])
			return nil
		}
		fmt.Printf("killed %s (processes %v); its agents are interrupted, and it starts again when next needed\n", pos[0], v.Processes)
		return nil

	case "services":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso services NAME")
		}
		xs, err := c.Exposures(ctx, pos[0])
		if err != nil {
			return err
		}
		reg := services.Registry()
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SERVICE\tSTATE\tENVS\tDEFAULT\tSETTINGS\tIN THE ISOLATION")
		for _, x := range xs {
			where := ""
			if svc, err := reg.Get(x.Service); err == nil {
				var addrs []string
				for _, port := range svc.Ports() {
					addrs = append(addrs, fmt.Sprintf("127.0.0.1:%d", port))
				}
				if _, ok := svc.(proxy.Mounter); ok {
					for _, n := range x.Envs {
						addrs = append(addrs, isolation.SharedRoot+"/"+n)
					}
				}
				for _, f := range x.Forwards {
					addrs = append(addrs, fmt.Sprintf("%d (Mac 127.0.0.1:%d)", f.Port, f.HostPort))
				}
				where = strings.Join(addrs, ",")
			}
			if !x.Enabled {
				fmt.Fprintf(tw, "%s\toff\t-\t-\t-\t-\n", x.Service)
				continue
			}
			envs := strings.Join(x.Envs, ",")
			if len(x.Missing) > 0 {
				envs += " (gone: " + strings.Join(x.Missing, ",") + ")"
			}
			fmt.Fprintf(tw, "%s\ton\t%s\t%s\t%s\t%s\n", x.Service, orDash(envs), orDash(x.Default), compact(x.Settings), where)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, x := range xs {
			for _, f := range x.Forwards {
				if f.Error != "" {
					fmt.Printf("%s %s is not forwarded: %s\n", x.Service, f.Env, f.Error)
				}
			}
		}
		if iso, err := c.Isolation(ctx, pos[0]); err == nil && iso.Proxies != "" && iso.Proxies != "up" {
			fmt.Println("proxy tunnel:", iso.Proxies)
		}
		return nil

	case "expose":
		if len(args) < 3 {
			return errors.New("usage: psps iso expose NAME SERVICE [ENV,...] [--only] [--default-env ENV] [flags]  (psps env help SERVICE)")
		}
		svc, err := services.Registry().Get(args[2])
		if err != nil {
			return err
		}
		var def string
		var only bool
		patch, pos, err := parsePatch("iso expose", svc.Settings(), append([]string{args[1]}, args[3:]...), func(fs *flag.FlagSet) {
			fs.StringVar(&def, "default-env", "", "the env the unsuffixed variables and bare addresses use")
			fs.BoolVar(&only, "only", false, "make ENV,... the whole list instead of adding to it")
		})
		if err != nil {
			return err
		}
		if len(pos) < 1 || len(pos) > 2 {
			return errors.New("usage: psps iso expose NAME SERVICE [ENV,...] [--only] [--default-env ENV]")
		}
		if only && len(pos) < 2 {
			return errors.New("--only needs the list: psps iso expose NAME SERVICE ENV,... --only")
		}
		req := api.Expose{Default: def, Settings: patch}
		var change string
		if len(pos) == 2 {
			cur, err := currentExposure(ctx, c, pos[0], svc.Name())
			if err != nil {
				return err
			}
			names := splitEnvs(pos[1])
			req.Envs, change = exposeEnvs(cur, names, only)
		}
		x, err := c.Expose(ctx, pos[0], svc.Name(), req)
		if err != nil {
			return err
		}
		printExposure(svc, pos[0], x, change)
		return nil

	case "unexpose":
		pos := parse(fs, args[1:])
		if len(pos) < 2 || len(pos) > 3 {
			return errors.New("usage: psps iso unexpose NAME SERVICE [ENV,...]")
		}
		if len(pos) == 3 {
			svc, err := services.Registry().Get(pos[1])
			if err != nil {
				return err
			}
			cur, err := currentExposure(ctx, c, pos[0], svc.Name())
			if err != nil {
				return err
			}
			envs, change, err := unexposeEnvs(cur, splitEnvs(pos[2]))
			if err != nil {
				return fmt.Errorf("%s for %s: %w", svc.Name(), pos[0], err)
			}
			x, err := c.Expose(ctx, pos[0], svc.Name(), api.Expose{Envs: envs})
			if err != nil {
				return err
			}
			printExposure(svc, pos[0], x, change)
			if len(x.Envs) == 0 {
				fmt.Printf("it stays on with no env; psps iso unexpose %s %s turns it off\n", pos[0], svc.Name())
			}
			return nil
		}
		if err := c.Unexpose(ctx, pos[0], pos[1]); err != nil {
			return err
		}
		if svc, err := services.Registry().Get(pos[1]); err == nil {
			if _, ok := svc.(proxy.Mounter); ok {
				fmt.Printf("%s is off for %s; its container was replaced without the shared folders, so running agents ended and start again on their next message\n", pos[1], pos[0])
				return nil
			}
			if _, ok := svc.(proxy.Forwarder); ok {
				fmt.Printf("%s is off for %s; the Mac no longer listens for its ports\n", pos[1], pos[0])
				return nil
			}
		}
		fmt.Printf("%s is off for %s; its files and variables are removed from the isolation\n", pos[1], pos[0])
		return nil

	case "login":
		pos := parse(fs, args[1:])
		switch len(pos) {
		case 1:
			return printCLIs(ctx, c, pos[0], os.Stdout)
		case 2:
			return loginCLI(ctx, c, pos[0], pos[1], os.Stdin, os.Stdout)
		}
		return errors.New("usage: psps iso login NAME [claude|codex]  (no CLI: show both logins)")

	case "logout":
		pos := parse(fs, args[1:])
		if len(pos) != 2 {
			return errors.New("usage: psps iso logout NAME claude|codex")
		}
		if err := c.CLILogout(ctx, pos[0], pos[1]); err != nil {
			return err
		}
		fmt.Printf("%s is logged out in %s; a token set with `psps iso env` stays\n", pos[1], pos[0])
		return nil

	case "account":
		pos := parse(fs, args[1:])
		switch len(pos) {
		case 2:
			iso, err := c.Isolation(ctx, pos[0])
			if err != nil {
				return err
			}
			if a := iso.Accounts[driver.Kind(pos[1])]; a != "" {
				fmt.Printf("%s in %s uses account %s\n", pos[1], pos[0], a)
			} else {
				fmt.Printf("%s in %s uses a login inside it (psps iso login %s)\n", pos[1], pos[0], pos[0])
			}
			return nil
		case 3:
			account := pos[2]
			if account == "-" {
				account = ""
			}
			if err := c.UseAccount(ctx, pos[0], pos[1], account); err != nil {
				return err
			}
			if account == "" {
				fmt.Printf("%s in %s goes back to a login inside it; its idle agents restart\n", pos[1], pos[0])
			} else {
				fmt.Printf("%s in %s uses account %s; its idle agents restart with it\n", pos[1], pos[0], account)
			}
			return nil
		}
		return errors.New("usage: psps iso account NAME claude|codex [ACCOUNT|-]")

	case "shell":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps iso shell NAME")
		}
		iso, err := c.Isolation(ctx, pos[0])
		if err != nil {
			return err
		}
		cmd, err := interactive(ctx, iso.Container, []string{"bash", "-l"})
		if err != nil {
			return err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
	return fmt.Errorf("unknown iso command %q", args[0])
}

// size is a VM's CPUs, memory, swap and disk limit; 0 and "" are
// container's defaults, no swap and no limit.
func size(cpus int, memory, swap, disk string) string {
	c, m := "default CPUs", "default memory"
	if cpus > 0 {
		c = strconv.Itoa(cpus) + " CPUs"
	}
	if memory != "" {
		m = memory + " memory"
	}
	if swap != "" {
		m += ", " + swap + " swap"
	}
	if disk != "" {
		m += ", " + disk + " disk"
	}
	return c + ", " + m
}

// diskUse is how much of its home the Mac holds, of the most it holds.
func diskUse(iso api.Isolation) string {
	if iso.DiskSize == 0 {
		return "-"
	}
	return gib(iso.DiskUsed) + "/" + gib(iso.DiskSize)
}

// gib is a size in gigabytes, to a tenth below 100; in megabytes below
// one.
func gib(n int64) string {
	if n < 1<<30 {
		return strconv.FormatInt(n>>20, 10) + "M"
	}
	g := float64(n) / (1 << 30)
	if g >= 100 || g == float64(int64(g)) {
		return strconv.FormatInt(int64(g+0.5), 10) + "G"
	}
	return strconv.FormatFloat(g, 'f', 1, 64) + "G"
}

// interactive builds argv in the isolation as the agent user, for this
// terminal. It talks to the isolation's runtime directly: a shell is
// between the user and the isolation.
func interactive(ctx context.Context, container string, argv []string) (*exec.Cmd, error) {
	cli := isolation.FindCLI(paths.Default().Data)
	if err := cli.RuntimeAvailable(isolation.RuntimeOf(container)); err != nil {
		return nil, err
	}
	return cli.Exec(ctx, container, isolation.ExecOpts{Interactive: true, TTY: true, User: isolation.AgentUser,
		Workdir: isolation.AgentHome, Env: []string{"HOME=" + isolation.AgentHome}}, argv...), nil
}

// currentExposure is what SERVICE serves ISO now; a service that is off
// has no envs.
func currentExposure(ctx context.Context, c *client.Client, iso, service string) (api.Exposure, error) {
	xs, err := c.Exposures(ctx, iso)
	if err != nil {
		return api.Exposure{}, err
	}
	for _, x := range xs {
		if x.Service == service && x.Enabled {
			return x, nil
		}
	}
	return api.Exposure{Service: service}, nil
}

func splitEnvs(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// exposeEnvs is the list to send for `iso expose ... ENV,...`: the names
// added to what is exposed now, or with only, the names alone. Envs no
// longer defined are dropped from what is kept, since the daemon refuses
// them. change says what moved, for the user to see.
func exposeEnvs(cur api.Exposure, names []string, only bool) ([]string, string) {
	envs := []string{}
	var added, removed []string
	if !only {
		for _, n := range cur.Envs {
			if !slices.Contains(cur.Missing, n) {
				envs = append(envs, n)
			}
		}
	}
	for _, n := range names {
		if !slices.Contains(envs, n) {
			envs = append(envs, n)
		}
	}
	for _, n := range envs {
		if !slices.Contains(cur.Envs, n) {
			added = append(added, n)
		}
	}
	for _, n := range cur.Envs {
		if !slices.Contains(envs, n) {
			removed = append(removed, n)
		}
	}
	return envs, describeChange(added, removed)
}

// unexposeEnvs is what stays exposed once names are taken out; each name
// must be exposed now.
func unexposeEnvs(cur api.Exposure, names []string) ([]string, string, error) {
	var notThere []string
	for _, n := range names {
		if !slices.Contains(cur.Envs, n) {
			notThere = append(notThere, n)
		}
	}
	if len(notThere) > 0 {
		return nil, "", fmt.Errorf("%s not exposed (exposed: %s)", strings.Join(notThere, ", "), orStr(strings.Join(cur.Envs, ", "), "none"))
	}
	envs := []string{}
	for _, n := range cur.Envs {
		if !slices.Contains(names, n) {
			envs = append(envs, n)
		}
	}
	return envs, describeChange(nil, names), nil
}

func describeChange(added, removed []string) string {
	var parts []string
	if len(added) > 0 {
		parts = append(parts, "added "+strings.Join(added, ","))
	}
	if len(removed) > 0 {
		parts = append(parts, "removed "+strings.Join(removed, ","))
	}
	if len(parts) == 0 {
		return "no env added"
	}
	return strings.Join(parts, ", ")
}

func printExposure(svc proxy.Service, iso string, x api.Exposure, change string) {
	if x.Warning != "" {
		defer fmt.Fprintln(os.Stderr, "warning: "+x.Warning)
	}
	if change != "" {
		change += "; now "
	}
	fmt.Printf("%s is on for %s: %senvs %s%s; settings %s\n", svc.Name(), iso, change, orStr(strings.Join(x.Envs, ","), "(none)"),
		map[bool]string{true: ", default " + x.Default}[x.Default != ""], compact(x.Settings))
	if _, ok := svc.(proxy.Mounter); ok {
		var at []string
		for _, n := range x.Envs {
			at = append(at, isolation.SharedRoot+"/"+n)
		}
		fmt.Printf("inside the isolation: %s; its container was replaced to mount them if they changed, so running agents ended and start again on their next message\n", orStr(strings.Join(at, ", "), "nothing"))
		return
	}
	if _, ok := svc.(proxy.Forwarder); ok {
		for _, f := range x.Forwards {
			fmt.Println(portproxy.Describe(f.Forward))
		}
		if len(x.Forwards) == 0 {
			fmt.Println("no port of the isolation's is on the Mac")
		}
		return
	}
	var addrs []string
	for _, port := range svc.Ports() {
		addrs = append(addrs, fmt.Sprintf("127.0.0.1:%d", port))
	}
	fmt.Printf("inside the isolation: %s; agents pick up its environment at their next idle moment\n", strings.Join(addrs, ", "))
}
