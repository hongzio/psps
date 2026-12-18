package isolation

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// assets holds the linux psps-shim, cross-compiled by `mise run shim` before
// the daemon is built. A plain `go build` embeds only the README, and image
// builds then fail with a message saying so.
//
//go:embed assets
var assets embed.FS

// Agent CLI versions are pinned: their protocols are what the drivers parse,
// so an upgrade is a decision, made here, with the driver tests rerun.
const (
	claudeCodeVersion = "2.1.327"
	codexVersion      = "0.170.0"
	// session-manager-plugin is the one binary ansible's aws_ssm needs that
	// no package manager carries; it needs no credentials of its own.
	ssmPluginVersion = "1.2.896.0"
)

const dockerfile = `FROM docker.io/library/node:22-bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git openssh-client curl procps ripgrep unzip postgresql-client \
 && rm -rf /var/lib/apt/lists/*
RUN case "$(dpkg --print-architecture)" in arm64) sub=ubuntu_arm64 ;; amd64) sub=ubuntu_64bit ;; esac \
 && curl -fsSLo /tmp/smp.deb "https://s3.amazonaws.com/session-manager-downloads/plugin/` + ssmPluginVersion + `/$sub/session-manager-plugin.deb" \
 && dpkg -i /tmp/smp.deb && rm /tmp/smp.deb
RUN npm install -g @anthropic-ai/claude-code@` + claudeCodeVersion + ` @openai/codex@` + codexVersion + ` \
 && npm cache clean --force
RUN usermod -l agent -d ` + AgentHome + ` -m node && groupmod -n agent node
# The credential proxies' side of the isolation lives in /etc/psps, written by
# ` + "`psps-shim sync`" + `: git's URL rewrite (included; git ignores it while absent)
# and the proxies' environment, for login and interactive shells alike.
RUN mkdir -p /etc/psps \
 && printf '[include]\n\tpath = /etc/psps/gitconfig\n' >> /etc/gitconfig \
 && printf '[ -r /etc/psps/env.sh ] && . /etc/psps/env.sh\n' > /etc/profile.d/psps.sh \
 && printf '[ -r /etc/psps/env.sh ] && . /etc/psps/env.sh\n' >> /etc/bash.bashrc
COPY psps-shim /usr/local/bin/psps-shim
ENTRYPOINT ["/usr/local/bin/psps-shim", "serve", "--uid", "1000", "--gid", "1000", "--user", "agent", "--home", "` + AgentHome + `"]
`

func shimBinary() ([]byte, error) {
	b, err := assets.ReadFile("assets/psps-shim")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("this psps was built without the linux shim; build with `mise run build`")
	}
	return b, err
}

// ImageTag names the base image by its content, so a new shim or a new
// Dockerfile is a new image and an existing isolation keeps the one it has.
func ImageTag() (string, error) {
	shim, err := shimBinary()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(dockerfile))
	h.Write(shim)
	return "psps-base:" + hex.EncodeToString(h.Sum(nil))[:12], nil
}

// EnsureImage builds the base image of runtime unless it already exists.
func (c CLI) EnsureImage(ctx context.Context, runtime string, progress io.Writer) (string, error) {
	if runtime == RuntimeKrun {
		return c.Krun.ensureImage(ctx, c.DNS, progress)
	}
	if c.Bin == "" {
		return "", errNoContainer
	}
	tag, err := ImageTag()
	if err != nil {
		return "", err
	}
	if c.ImageExists(ctx, tag) {
		return tag, nil
	}
	shim, _ := shimBinary()
	dir, err := os.MkdirTemp("", "psps-image")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "psps-shim"), shim, 0o755); err != nil {
		return "", err
	}
	return tag, c.Build(ctx, tag, dir, progress)
}

// Names of what one isolation owns, from its ID.
// ContainerName is a new isolation's container; its network and volumes
// are named after the container, an isolation's from gero's time too.
func ContainerName(id string) string      { return "psps-" + id }
func NetworkName(container string) string { return container + "-net" }
func HomeVolume(container string) string  { return container + "-home" }
func StateVolume(container string) string { return container + "-state" }

// Spec is an isolation's VM as Create makes it.
type Spec struct {
	Container string `json:"container"`
	Image     string `json:"image"`
	CPUs      int    `json:"cpus,omitempty"`
	Memory    string `json:"memory,omitempty"`
	Swap      bool   `json:"swap,omitempty"`
	// Disk is the most a krun VM's home volume holds, in bytes; 0 is the
	// volume's own size (DiskBytes).
	Disk    int64   `json:"disk,omitempty"`
	Network string  `json:"network,omitempty"`
	Fence   bool    `json:"fence"`
	Mounts  []Mount `json:"mounts,omitempty"`
}

// Create starts container afresh for its isolation. Its
// volumes are created if missing and reused if present, which is how a
// container is recreated without losing agents' sessions and workspaces.
// A container that may have swap gets CAP_SYS_ADMIN, which swapon needs:
// container has no option for swap, so root makes a swap file. A krun VM's
// root has every capability, and its fence is its own (krun.Config).
func (c CLI) Create(ctx context.Context, s Spec) error {
	if IsKrun(s.Container) {
		return c.Krun.create(ctx, s, c.DNS)
	}
	container, image, cpus, memory, swap, network, mounts := s.Container, s.Image, s.CPUs, s.Memory, s.Swap, s.Network, s.Mounts
	for _, v := range []string{HomeVolume(container), StateVolume(container)} {
		if err := c.VolumeEnsure(ctx, v); err != nil {
			return err
		}
	}
	if network != "" {
		if err := c.NetworkEnsure(ctx, network); err != nil {
			return err
		}
	}
	var caps []string
	if swap {
		caps = []string{"CAP_SYS_ADMIN"}
	}
	return c.Run(ctx, RunSpec{
		Name:    container,
		Image:   image,
		CPUs:    cpus,
		Memory:  memory,
		Caps:    caps,
		Network: network,
		Volumes: [][2]string{
			{HomeVolume(container), AgentHome},
			{StateVolume(container), StateRoot(container)},
		},
		Mounts: mounts,
		Labels: map[string]string{label(container): container},
	})
}

func label(container string) string {
	if Gero(container) {
		return "dev.gero.isolation"
	}
	return "dev.psps.isolation"
}
