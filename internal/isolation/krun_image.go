package isolation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/hongzio/psps/internal/krun"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
)

// krunBuildRev is the way a krun image is built: a change to it is a new
// image, as a change to the Dockerfile is.
const krunBuildRev = "1"

// krunExtraSteps are what a krun image has besides the Dockerfile's:
// mke2fs, which builds the image and makes its VMs' volumes.
var krunExtraSteps = []vmexec.BuildStep{{Run: "command -v mke2fs >/dev/null || (apt-get update && apt-get install -y --no-install-recommends e2fsprogs && rm -rf /var/lib/apt/lists/*)"}}

// KrunImageTag names the krun image by what it is built from, as ImageTag
// the container one.
func KrunImageTag() (string, error) {
	shim, err := shimBinary()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(dockerfile))
	h.Write(shim)
	h.Write([]byte(krunBuildRev))
	return krunImagePrefix + hex.EncodeToString(h.Sum(nil))[:12], nil
}

// dockerfileSpec is what the Dockerfile says, for a build without docker:
// its base, its steps and its entrypoint.
type dockerfileSpec struct {
	From       string
	Steps      []vmexec.BuildStep
	Entrypoint []string
}

// parseDockerfile reads the instructions psps's Dockerfile uses: FROM, RUN,
// COPY and ENTRYPOINT (in its JSON form).
func parseDockerfile(df string) (dockerfileSpec, error) {
	var spec dockerfileSpec
	var lines []string
	cont := ""
	for _, raw := range strings.Split(df, "\n") {
		t := strings.TrimSpace(raw)
		if strings.HasPrefix(t, "#") || (t == "" && cont == "") {
			continue
		}
		// As docker, a line ending in a backslash runs on into the next,
		// the backslash and the line break gone.
		if s, ok := strings.CutSuffix(raw, "\\"); ok {
			cont += s
			continue
		}
		lines = append(lines, cont+raw)
		cont = ""
	}
	if cont != "" {
		lines = append(lines, cont)
	}
	for _, l := range lines {
		ins, rest, _ := strings.Cut(strings.TrimSpace(l), " ")
		rest = strings.TrimSpace(rest)
		switch strings.ToUpper(ins) {
		case "FROM":
			spec.From = rest
		case "RUN":
			spec.Steps = append(spec.Steps, vmexec.BuildStep{Run: rest})
		case "COPY":
			f := strings.Fields(rest)
			if len(f) != 2 {
				return spec, fmt.Errorf("Dockerfile: COPY %s: one source and one destination only", rest)
			}
			spec.Steps = append(spec.Steps, vmexec.BuildStep{Copy: f[0], Dest: f[1], Mode: 0o755})
		case "ENTRYPOINT":
			if err := json.Unmarshal([]byte(rest), &spec.Entrypoint); err != nil {
				return spec, fmt.Errorf("Dockerfile: ENTRYPOINT must be a JSON list: %w", err)
			}
		default:
			return spec, fmt.Errorf("Dockerfile: %s is not supported for krun images", ins)
		}
	}
	if spec.From == "" {
		return spec, fmt.Errorf("Dockerfile: no FROM")
	}
	return spec, nil
}

// ensureImage builds the krun image unless it is built: the base image's
// layers pulled, then unpacked, the Dockerfile's steps run on them and the
// result written as a disk, all in a VM of its own.
func (k Krun) ensureImage(ctx context.Context, dns []string, progress io.Writer) (string, error) {
	ref, err := KrunImageTag()
	if err != nil {
		return "", err
	}
	if k.imageExists(ref) {
		return ref, nil
	}
	if err := k.available(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(k.Dir, "images"), 0o700); err != nil {
		return "", err
	}
	// One build at a time; one that waited finds the image built.
	lock, err := os.OpenFile(k.imageDir(ref)+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return "", err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if k.imageExists(ref) {
		return ref, nil
	}
	if progress == nil {
		progress = io.Discard
	}
	if err := k.build(ctx, ref, dns, progress); err != nil {
		return "", fmt.Errorf("building krun image %s: %w", ref, err)
	}
	return ref, nil
}

func (k Krun) imageExists(ref string) bool {
	_, err := os.Stat(k.imageConfig(ref))
	return err == nil
}

func (k Krun) build(ctx context.Context, ref string, dns []string, progress io.Writer) error {
	df, err := parseDockerfile(dockerfile)
	if err != nil {
		return err
	}
	shim, err := shimBinary()
	if err != nil {
		return err
	}
	base, err := pull(ctx, df.From, filepath.Join(k.Dir, "layers"), progress)
	if err != nil {
		return err
	}
	dir := k.buildDir(ref)
	os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Join(dir, "layers"), 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	spec := vmexec.BuildSpec{Env: base.Env, Device: "/dev/vda", DNS: []string{krun.GatewayIP}}
	for i, l := range base.Layers {
		name := fmt.Sprintf("layers/%d.tar.gz", i)
		if err := os.Link(l, filepath.Join(dir, name)); err != nil {
			return err
		}
		spec.Layers = append(spec.Layers, name)
	}
	if err := os.WriteFile(filepath.Join(dir, "psps-shim"), shim, 0o755); err != nil {
		return err
	}
	for _, st := range append(df.Steps, krunExtraSteps...) {
		if st.Copy != "" {
			if st.Copy != "psps-shim" {
				return fmt.Errorf("Dockerfile: COPY %s: only psps-shim is in a krun build's context", st.Copy)
			}
		}
		spec.Steps = append(spec.Steps, st)
	}
	if err := writeJSON(filepath.Join(dir, vmexec.BuildFile), spec); err != nil {
		return err
	}
	out := filepath.Join(dir, "rootfs.img")
	if err := sparse(out, krunRootSize); err != nil {
		return err
	}
	cfg := krun.Config{
		CPUs: min(runtime.NumCPU(), 8), MemoryMiB: 4096,
		Root:  dir,
		Disks: []krun.Disk{{Path: out}},
		Exec:  "/psps-shim", Args: []string{"vm-build"},
		Env:   []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		Fence: true, DNS: dns,
	}
	if err := writeJSON(filepath.Join(dir, krun.ConfigFile), cfg); err != nil {
		return err
	}
	fmt.Fprintf(progress, "psps: building %s in a VM\n", ref)
	cmd := exec.CommandContext(ctx, k.Self, "krun", "run", dir)
	var tb tailBuffer
	w := io.MultiWriter(&tb, progress)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w\n%s", err, tb.String())
	}
	img := krunImage{Env: base.Env, Entrypoint: df.Entrypoint, Shim: shimproto.Version}
	if len(img.Entrypoint) == 0 {
		img.Entrypoint = base.Entrypoint
	}
	final := k.imageDir(ref)
	os.RemoveAll(final)
	if err := os.MkdirAll(final, 0o700); err != nil {
		return err
	}
	if err := os.Rename(out, k.imageRootfs(ref)); err != nil {
		return err
	}
	return writeJSON(k.imageConfig(ref), img)
}
