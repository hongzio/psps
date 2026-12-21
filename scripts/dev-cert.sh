#!/bin/sh
# Makes a code signing identity of your own for your builds of psps: a
# self-signed certificate and its key, in your login keychain. A build
# signed with it (PSPS_CODESIGN_IDENTITY, see mise.toml) keeps what macOS
# allowed psps, such as a disk under /Volumes, from one build to the next;
# an ad hoc build is asked again every time.
# It is yours alone: it signs your builds, not releases, and never leaves
# this Mac. Nothing trusts it, and nothing needs to.
# Usage: sh scripts/dev-cert.sh [NAME]   (default: "psps dev code signing")
set -eu

name=${1:-psps dev code signing}
die() {
    echo "dev-cert: $*" >&2
    exit 1
}

if security find-identity -p codesigning | grep -qF "\"$name\""; then
    die "an identity named \"$name\" is in your keychain already"
fi
command -v openssl >/dev/null || die "no openssl"

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cat >"$dir/cfg" <<EOF
[req]
distinguished_name = dn
prompt = no
[dn]
CN = $name
[ext]
keyUsage = critical, digitalSignature
extendedKeyUsage = critical, codeSigning
basicConstraints = critical, CA:false
EOF
openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -config "$dir/cfg" -extensions ext \
    -keyout "$dir/key.pem" -out "$dir/cert.pem" 2>/dev/null
# The keychain reads only the older PKCS#12 ciphers.
pass=$(openssl rand -hex 16)
openssl pkcs12 -export -inkey "$dir/key.pem" -in "$dir/cert.pem" -name "$name" \
    -keypbe PBE-SHA1-3DES -certpbe PBE-SHA1-3DES -macalg sha1 -passout "pass:$pass" -out "$dir/id.p12"
security import "$dir/id.p12" -k "$HOME/Library/Keychains/login.keychain-db" -P "$pass" -T /usr/bin/codesign >/dev/null

echo "made \"$name\"; to sign your builds with it, put in mise.local.toml:"
echo
echo "[env]"
echo "PSPS_CODESIGN_IDENTITY = \"$name\""
echo
echo "The first build asks whether codesign may use its key: Always Allow."
