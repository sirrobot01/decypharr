#!/bin/sh
# Regenerates the archive fixtures. Needs 7zz, zip and Docker (for rar).
# RARBIN points at a directory with rar/ (7.x) and r6/rar/ (6.x, for RAR4).
set -eu
cd "$(dirname "$0")"
: "${RARBIN:?set RARBIN}"
rm -rf src && mkdir src
python3 - <<'PY'
import random
r = random.Random(1)
open("src/movie.mkv", "wb").write(b"\x1a\x45\xdf\xa3" + bytes(r.getrandbits(8) for _ in range(512 * 1024 - 4)))
open("src/small.mkv", "wb").write(b"\x1a\x45\xdf\xa3" + bytes(r.getrandbits(8) for _ in range(96 * 1024 - 4)))
open("src/movie.nfo", "w").write("release notes\n" * 40)
open("src/text.mkv", "wb").write(b"\x1a\x45\xdf\xa3" + b"compressible " * 8000)
PY
rar() { docker run --rm --platform linux/amd64 -v "$PWD:/w" -v "$RARBIN:/rb" -w /w debian:12-slim "/rb/$1" "${@:2}" >/dev/null; }
mk() { rm -rf "$1" && mkdir -p "$1"; }

mk rar5-multi;      rar rar/rar a -ep -m0 -v32k -ma5 rar5-multi/movie.rar src/movie.mkv
mk rar5-files;      rar rar/rar a -ep -m0 -ma5 rar5-files/movie.rar src/small.mkv src/movie.nfo
mk rar5-aes;        rar rar/rar a -ep -m0 -v64k -ma5 -psecret rar5-aes/movie.rar src/movie.mkv
mk rar5-hp;         rar rar/rar a -ep -m0 -v64k -ma5 -hpsecret rar5-hp/movie.rar src/movie.mkv
mk rar5-compressed; rar rar/rar a -ep -m3 -ma5 rar5-compressed/movie.rar src/text.mkv
mk rar4-multi;      rar r6/rar/rar a -ep -m0 -v32k -ma4 -vn rar4-multi/movie.rar src/movie.mkv
mk rar4-aes;        rar r6/rar/rar a -ep -m0 -v64k -ma4 -vn -psecret rar4-aes/movie.rar src/movie.mkv
mk rar4-hp;         rar r6/rar/rar a -ep -m0 -v64k -ma4 -vn -hpsecret rar4-hp/movie.rar src/movie.mkv
# RAR 2.9 hashes passwords of 29 or more characters differently.
mk rar4-hp-long;    rar r6/rar/rar a -ep -m0 -ma4 -hp0123456789abcdefghijklmnopqrstuvwxyz rar4-hp-long/movie.rar src/movie.nfo

mk 7z-single;     (cd src && 7zz a -mx0 ../7z-single/movie.7z small.mkv >/dev/null)
mk 7z-multi;      (cd src && 7zz a -mx0 -v64k ../7z-multi/movie.7z movie.mkv >/dev/null)
mk 7z-firstsmall; (cd src && 7zz a -mx0 -v32k -v64k ../7z-firstsmall/movie.7z movie.mkv >/dev/null)
mk 7z-aes;        (cd src && 7zz a -mx0 -mhe=on -psecret -v64k ../7z-aes/movie.7z movie.mkv movie.nfo >/dev/null)
mk 7z-solid;      (cd src && 7zz a -mx0 -ms=on ../7z-solid/movie.7z small.mkv movie.nfo >/dev/null)
mk 7z-compressed; (cd src && 7zz a -mx5 ../7z-compressed/movie.7z text.mkv >/dev/null)
mk 7z-rar;        (cd rar5-multi && 7zz a -mx0 ../7z-rar/movie.7z ./*.rar >/dev/null)

mk zip-stored;    (cd src && zip -q -0 ../zip-stored/movie.zip small.mkv movie.nfo)
mk zip-split;     (cd src && zip -q -0 -s 64k ../zip-split/movie.zip movie.mkv)
mk zip-crypt;     (cd src && zip -q -0 -P secret ../zip-crypt/movie.zip small.mkv)
mk zip-deflate;   (cd src && zip -q -9 ../zip-deflate/movie.zip movie.nfo)

mk media; cp src/small.mkv media/movie.mkv
rm -rf src
