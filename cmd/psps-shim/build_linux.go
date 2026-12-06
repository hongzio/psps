package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
)

// vmBuild builds a krun isolation's image in the VM it is the main process
// of, whose root is the build directory (vmexec.BuildSpec).
func vmBuild(args []string) error {
	b, err := os.ReadFile("/" + vmexec.BuildFile)
	if err != nil {
		return err
	}
	var spec vmexec.BuildSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return err
	}
	work := "/" + vmexec.BuildWork
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", work, "tmpfs", 0, "size=90%,mode=0755"); err != nil {
		return fmt.Errorf("tmpfs: %w", err)
	}
	rootDir := filepath.Join(work, "root")
	if err := os.Mkdir(rootDir, 0o755); err != nil {
		return err
	}

	// What the build reads from the build directory is opened before the
	// build changes its root to the image's: from then on, a path in a
	// layer, a symlink among them, can only ever lead into the image.
	var layers []*os.File
	for _, l := range spec.Layers {
		f, err := os.Open("/" + l)
		if err != nil {
			return err
		}
		layers = append(layers, f)
	}
	copies := map[int]*os.File{}
	for i, st := range spec.Steps {
		if st.Copy != "" {
			f, err := os.Open("/" + st.Copy)
			if err != nil {
				return err
			}
			copies[i] = f
		}
	}
	outer, err := os.Open("/")
	if err != nil {
		return err
	}
	if err := unix.Chroot(rootDir); err != nil {
		return err
	}
	os.Chdir("/")

	for i, f := range layers {
		fmt.Printf("psps: unpacking layer %d of %d\n", i+1, len(layers))
		if err := applyLayer(f); err != nil {
			return fmt.Errorf("layer %s: %w", spec.Layers[i], err)
		}
		f.Close()
	}
	var resolv strings.Builder
	for _, ns := range spec.DNS {
		fmt.Fprintf(&resolv, "nameserver %s\n", ns)
	}
	writeReplacing("/etc/resolv.conf", resolv.String())

	mounted, err := mountChrootFS("/")
	if err != nil {
		return err
	}
	env := append([]string{"HOME=/root"}, spec.Env...)
	for i, st := range spec.Steps {
		switch {
		case st.Run != "":
			fmt.Printf("psps: RUN %s\n", firstLine(st.Run))
			cmd := exec.Command("/bin/sh", "-c", st.Run)
			cmd.Env, cmd.Dir = env, "/"
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
			if err := cmd.Run(); err != nil {
				unmountAll(mounted)
				return fmt.Errorf("RUN %s: %w", firstLine(st.Run), err)
			}
		case st.Copy != "":
			fmt.Printf("psps: COPY %s %s\n", st.Copy, st.Dest)
			if err := copyIn(copies[i], st.Dest, os.FileMode(st.Mode)); err != nil {
				unmountAll(mounted)
				return err
			}
		}
	}
	unmountAll(mounted)
	os.RemoveAll("/tmp")
	// Sticky as /tmp is everywhere: Go takes os.ModeSticky, not 0o1000,
	// and without it Claude opens no socket for other sessions to message.
	os.Mkdir("/tmp", os.ModeSticky|0o777)
	os.Chmod("/tmp", os.ModeSticky|0o777)

	// Back out to the VM's own root, which has the device, to write the
	// image with the mke2fs the image now has.
	if err := outer.Chdir(); err != nil {
		return err
	}
	if err := unix.Chroot("."); err != nil {
		return err
	}
	return mke2fs(rootDir, spec.Device)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 100 {
		s = s[:100] + "..."
	}
	return s
}

func copyIn(src *os.File, dest string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(path.Dir(dest), 0o755); err != nil {
		return err
	}
	os.Remove(dest)
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(dest, mode)
}

// mke2fs writes the tree at dir to dev as an ext4 filesystem, running the
// tree's own mke2fs through its own loader.
func mke2fs(dir, dev string) error {
	libs := []string{filepath.Join(dir, "usr/lib/aarch64-linux-gnu"), filepath.Join(dir, "lib/aarch64-linux-gnu")}
	loader := filepath.Join(dir, "usr/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1")
	bin := ""
	for _, p := range []string{"usr/sbin/mke2fs", "sbin/mke2fs"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
			bin = filepath.Join(dir, p)
			break
		}
	}
	if bin == "" {
		return errors.New("the image has no mke2fs (e2fsprogs)")
	}
	fmt.Println("psps: writing the image")
	cmd := exec.Command(loader, "--library-path", strings.Join(libs, ":"), bin,
		"-q", "-F", "-t", "ext4", "-L", "psps-root", "-E", "root_owner=0:0", "-d", dir, dev)
	cmd.Env = []string{"MKE2FS_CONFIG=" + filepath.Join(dir, "etc/mke2fs.conf")}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mke2fs: %w: %s", err, bytes.TrimSpace(out.Bytes()))
	}
	unix.Sync()
	return nil
}

// applyLayer unpacks one gzipped OCI layer at /: its whiteouts first,
// which remove what the layers before it had, then its files.
func applyLayer(f *os.File) error {
	for pass := 0; pass < 2; pass++ {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		zr, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		tr := tar.NewReader(zr)
		var links []*tar.Header
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			name := path.Clean("/" + h.Name)
			dir, base := path.Split(name)
			whiteout := strings.HasPrefix(base, ".wh.")
			if pass == 0 {
				switch {
				case base == ".wh..wh..opq":
					ents, _ := os.ReadDir(dir)
					for _, e := range ents {
						os.RemoveAll(path.Join(dir, e.Name()))
					}
				case whiteout:
					os.RemoveAll(path.Join(dir, strings.TrimPrefix(base, ".wh.")))
				}
				continue
			}
			if whiteout || name == "/" {
				continue
			}
			if h.Typeflag == tar.TypeLink {
				links = append(links, h)
				continue
			}
			if err := extract(tr, h, name); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		for _, h := range links {
			name := path.Clean("/" + h.Name)
			os.RemoveAll(name)
			if err := os.Link(path.Clean("/"+h.Linkname), name); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		zr.Close()
	}
	return nil
}

func extract(r io.Reader, h *tar.Header, name string) error {
	mode := uint32(h.Mode & 0o7777)
	os.MkdirAll(path.Dir(name), 0o755)
	switch h.Typeflag {
	case tar.TypeDir:
		if st, err := os.Lstat(name); err != nil || !st.IsDir() {
			os.RemoveAll(name)
			if err := os.Mkdir(name, 0o755); err != nil {
				return err
			}
		}
	case tar.TypeReg:
		os.RemoveAll(name)
		f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, r); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	case tar.TypeSymlink:
		os.RemoveAll(name)
		if err := os.Symlink(h.Linkname, name); err != nil {
			return err
		}
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		os.RemoveAll(name)
		t := map[byte]uint32{tar.TypeChar: unix.S_IFCHR, tar.TypeBlock: unix.S_IFBLK, tar.TypeFifo: unix.S_IFIFO}[h.Typeflag]
		if err := unix.Mknod(name, t|mode, int(unix.Mkdev(uint32(h.Devmajor), uint32(h.Devminor)))); err != nil {
			return err
		}
	default:
		return nil
	}
	if err := os.Lchown(name, h.Uid, h.Gid); err != nil {
		return err
	}
	for k, v := range h.PAXRecords {
		if x, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
			unix.Lsetxattr(name, x, []byte(v), 0)
		}
	}
	if h.Typeflag != tar.TypeSymlink {
		// After chown, which clears setuid bits.
		if err := unix.Chmod(name, mode); err != nil {
			return err
		}
		unix.UtimesNano(name, []unix.Timespec{unix.NsecToTimespec(h.ModTime.UnixNano()), unix.NsecToTimespec(h.ModTime.UnixNano())})
	}
	return nil
}
