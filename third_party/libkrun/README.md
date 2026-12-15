# libkrun, as psps builds it

psps runs krun isolations' VMs on its own build of
[libkrun](https://github.com/containers/libkrun): the upstream commit
`UPSTREAM` names, with the fixes in `patches/` that upstream has not
released yet. A release carries the build in its tarball, and Homebrew puts
it in psps's `libexec`, where psps looks first. libkrunfw, the VMs'
kernel, stays Homebrew's.

`mise run libkrun` makes the build (Rust and zig come with the task) and
puts `libkrun.dylib` in the repo's `libexec/`, beside `bin/psps`;
`mise run build` does it first. A build is cached under
`~/Library/Caches/psps/libkrun/`, keyed by everything that goes into it,
so it runs again only when the commit, a patch, the features or the
toolchain changes. It has to link nothing but the system's libraries, so
the same file runs on any Apple silicon Mac.

## The patches

- `0001` stops the vsock muxer spinning a core when a VM's exec socket has
  data and the guest has no RX buffer for it (upstream `ca6afe4`,
  `9f005b2` on main, which is libkrun 2.0's API; ported to 1.19.x for the
  Unix proxy, the only kind psps uses).
- `0002` stops it spinning for five seconds after every exec the guest
  side closes first: the shut-down socket stayed armed until the reaper
  dropped the proxy (upstream `6e667bb` on main stops it the same way,
  removing the proxy at once).

## Moving to a new upstream

1. Set `commit` (and `branch`) in `UPSTREAM`.
2. Apply `patches/` on it (`git am`), fixing what no longer applies; drop a
   patch upstream now has. With none left and Homebrew's libkrun at that
   version, psps can go back to depending on Homebrew's libkrun.
3. Regenerate them with `git format-patch` and run the device tests:
   `cargo test -p krun-devices --features blk,net --lib vsock`.
