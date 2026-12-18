package vmexec

// BuildSpec is how a krun isolation's image is built, in a VM of its own
// whose root is the build directory: the layers of the base image unpacked
// in order, the Dockerfile's steps run on them, and the result written as
// an ext4 filesystem to Device. psps writes it as BuildFile; `psps-shim
// vm-build` reads it.
type BuildSpec struct {
	Layers []string    `json:"layers"` // gzipped tars, in the build directory
	Env    []string    `json:"env"`
	Steps  []BuildStep `json:"steps"`
	Device string      `json:"device"`
	DNS    []string    `json:"dns"`
}

// BuildStep is one RUN (a shell command) or COPY (a file of the build
// directory to Dest).
type BuildStep struct {
	Run  string `json:"run,omitempty"`
	Copy string `json:"copy,omitempty"`
	Dest string `json:"dest,omitempty"`
	Mode uint32 `json:"mode,omitempty"`
}

// BuildFile is the spec's name in the build directory; BuildWork the
// directory there the build unpacks into, a tmpfs in the VM.
const (
	BuildFile = "build.json"
	BuildWork = "work"
)

// InitSpec is what `psps-shim vm-init` sets a krun isolation's VM up with,
// as InitFile in the share tagged InitTag: a file, since libkrun hands the
// main process its arguments on the kernel's command line, which is short
// and takes "--" for itself.
type InitSpec struct {
	DNS        []string    `json:"dns"`
	Disks      []InitDisk  `json:"disks"`
	Shares     []InitShare `json:"shares"`
	Entrypoint []string    `json:"entrypoint"`
}

// InitDisk is an ext4 disk mounted at Dir, made on its first use. Size is
// the most its filesystem holds, in bytes: 0 is the whole disk. vm-init
// checks it before mounting it when it was not left clean, and resizes it
// to Size when it is another (PlanDisk): a shim from before
// shimproto.DiskVersion does neither and fills the disk. Tmp puts /tmp and
// /var/tmp on it, so that its Size holds them too; a shim from before
// shimproto.DiskVersion leaves them on the root disk.
type InitDisk struct {
	Device string `json:"device"`
	Dir    string `json:"dir"`
	Size   int64  `json:"size,omitempty"`
	Tmp    bool   `json:"tmp,omitempty"`
}

// InitShare is a folder of the Mac's, by its virtiofs tag.
type InitShare struct {
	Tag      string `json:"tag"`
	Dir      string `json:"dir"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

const (
	InitTag  = "psps-init"
	InitFile = "init.json"
)
