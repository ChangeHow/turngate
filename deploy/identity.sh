#!/bin/sh
# Issue one server identity with a dedicated, single-use CA. Run separately
# on each endpoint, in a private runtime directory outside the checkout.
set -eu
umask 077

if [ "$#" -ne 2 ]; then
    echo 'Usage: sh identity.sh <server-dns-name> <new-absolute-directory>' >&2
    exit 2
fi
name=$1
dir=$2
case "$dir" in
    /*) ;;
    *) echo 'Use an absolute output directory' >&2; exit 2 ;;
esac
case "$name" in
    ''|*[!a-zA-Z0-9.-]*|[.-]*|*[.-]|*..*|*.-*|*-.*)
        echo 'Use a DNS name without wildcards' >&2
        exit 2 ;;
esac
if [ "${#name}" -gt 253 ] || ! printf '%s\n' "$name" | LC_ALL=C awk -F. '
    { for (i = 1; i <= NF; i++) if (length($i) > 63) exit 1 }
    /^[0-9.]+$/ { exit 1 }
'; then
    echo 'Invalid server DNS name' >&2
    exit 2
fi

# An existing output directory may contain an active identity. Never reuse it.
mkdir -m 700 "$dir"
cd "$dir"
trap 'rm -f issuer.key server.csr extensions.cnf' EXIT
trap 'exit 1' HUP INT TERM
openssl req -new -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc \
    -subj '/CN=Turngate dedicated issuer' -days 366 \
    -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' \
    -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout issuer.key -out ca.pem
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc \
    -subj '/CN=Turngate server' -keyout server.key -out server.csr
cat >extensions.cnf <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=DNS:$name
EOF
openssl x509 -req -in server.csr -CA ca.pem -CAkey issuer.key \
    -set_serial "0x$(openssl rand -hex 16)" -days 365 -extfile extensions.cnf -out server.pem
openssl verify -CAfile ca.pem -purpose sslserver -verify_hostname "$name" server.pem
openssl x509 -in ca.pem -noout -fingerprint -sha256
