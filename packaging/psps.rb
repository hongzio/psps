class Psps < Formula
  desc "Run Claude Code and Codex agents inside isolated Linux VMs"
  homepage "https://github.com/hongzio/psps"
  url "https://github.com/hongzio/psps/releases/download/v@VERSION@/psps-@VERSION@-darwin-arm64.tar.gz"
  # Said outright: from the file name Homebrew would read the "64" of arm64.
  version "@VERSION@"
  sha256 "@SHA256@"

  # The release's own binary (scripts/release.sh), so no Go toolchain here:
  # pure Go, with the linux shim it puts in the isolations embedded, signed
  # to use the Hypervisor framework. The shim is linux/arm64: Apple silicon
  # only. An isolation's VM is run by psps itself on libkrun (krun), or by
  # Apple's container, which is not a dependency: install it to make
  # container isolations (`psps iso create --runtime container`). The
  # libkrun is psps's own build, in the release with fixes upstream has not
  # released yet (third_party/libkrun in the repo); libkrunfw, the VMs'
  # kernel, is Homebrew's.
  depends_on arch: :arm64
  depends_on "libkrunfw"
  depends_on :macos

  def install
    bin.install "psps"
    # Where psps looks for libkrun before Homebrew's lib.
    libexec.install "libkrun.dylib"
  end

  def caveats
    <<~EOS
      psps runs its daemon as a LaunchAgent of yours; any psps command starts it,
      and after `brew upgrade psps` the next one moves it onto the new version.

      Isolations run on libkrun (`--runtime krun`) or on Apple's container,
      which psps no longer installs; for container isolations:
        brew install container && container system start

      Once, for the network fence that keeps container isolations off the Mac
      and the LAN (a krun isolation's fence is in psps itself):
        sudo psps pf install
      The fence helper is a copy of psps. After an upgrade, run that again only
      if psps says to (`psps iso ls`, `psps pf status`).

      Before `brew uninstall psps`:
        psps daemon uninstall
        sudo psps pf uninstall
    EOS
  end

  test do
    assert_equal "psps #{version}", shell_output("#{bin}/psps version").strip
  end
end
