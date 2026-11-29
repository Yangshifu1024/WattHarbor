#!/bin/sh
# 为本开发项目生成并保留 MySQL 服务证书。
set -eu
umask 077
cd /tls
chmod 755 .

if [ -s ca.pem ] && [ -s server-cert.pem ] && [ -s server-key.pem ]; then
    openssl verify -CAfile ca.pem -verify_hostname mysql server-cert.pem
    exit 0
fi

stage=$(mktemp -d /tls/.issue.XXXXXX)
trap 'rm -rf "$stage"' EXIT
openssl req -new -newkey rsa:2048 -nodes -x509 -sha256 -days 1825 \
    -subj '/CN=WattHarbor Development MySQL CA' \
    -addext 'basicConstraints=critical,CA:TRUE' \
    -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout "$stage/ca-key.pem" -out "$stage/ca.pem"
openssl req -new -newkey rsa:2048 -nodes -sha256 -subj '/CN=mysql' \
    -addext 'subjectAltName=DNS:mysql,IP:127.0.0.1' \
    -addext 'extendedKeyUsage=serverAuth' \
    -keyout "$stage/server-key.pem" -out "$stage/server.csr"
openssl x509 -req -sha256 -days 730 -in "$stage/server.csr" -CA "$stage/ca.pem" \
    -CAkey "$stage/ca-key.pem" -CAcreateserial -copy_extensions copy -out "$stage/server-cert.pem"
chmod 644 "$stage/ca.pem" "$stage/server-cert.pem"
chown mysql:mysql "$stage/server-key.pem"
mv "$stage/ca.pem" "$stage/server-cert.pem" "$stage/server-key.pem" .
