#!/bin/sh
set -eu
[ "$#" = 1 ] || { echo "usage: $0 output-directory" >&2; exit 64; }
root=$(realpath "$(dirname "$0")/..")
out=$1
mkdir -p "$out"
cc=${CC:-cc}
tmp=$(mktemp "$out/.helper.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
trap 'exit 1' HUP INT TERM

# FreeBSD builds also run in older base userlands.
link=
if [ "$(uname -s)" = FreeBSD ]; then link="-static -s"; fi
# CC and the compiler/linker flags are conventional space-separated lists.
libs=-lcrypto
case $(uname -s) in
    FreeBSD) flags=-D_ST_FLAGS_PRESENT_=1 ;;
    Linux)
        flags="-D_GNU_SOURCE -D_FILE_OFFSET_BITS=64"
        # cpdup declares strlcpy on Linux. Older libcs need libbsd for it.
        # shellcheck disable=SC2086
        if ! printf '%s\n' '#include <string.h>' 'int main(void) { char s[2]; return strlcpy(s, "a", 2); }' |
            $cc ${CPPFLAGS-} ${CFLAGS-} $flags -x c - ${LDFLAGS-} -o /dev/null 2>/dev/null; then
            libs="$libs -lbsd"
        fi
        ;;
    *) echo "cpdup requires FreeBSD or Linux" >&2; exit 69 ;;
esac
# shellcheck disable=SC2086
$cc ${CPPFLAGS-} ${CFLAGS--O2} -Wno-deprecated-declarations $flags \
    "$root"/external/cpdup/src/*.c ${LDFLAGS-} $link $libs -o "$tmp"
chmod 0555 "$tmp"
mv -f "$tmp" "$out/cpdup"
