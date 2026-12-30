package sh

import (
	"fmt"
	"strings"
)

type shFunc struct {
	name string
	code string
	uses []string
}

var funcs = map[string]*shFunc{}

func register(f *shFunc) {
	funcs[f.name] = f
}

// commonChars are the ASCII characters that a scan for the next special character skips, the
// most frequent first: a bracket stops at the first member that matches. The others, like \,
// take the slow way through u8char, which handles every byte. ] comes first, - last, so both
// are members, and [ isn't followed by : . or =, which would start a class.
const commonChars = "]etaoinsrhldcumfpgwybvkxjqz[ETAOINSRHLDCUMFPGWYBVKXJQZ0123456789 ./_,:;=+'\"()<>{}@#$%&*?|~^!`-"

// byteClasses are the bytes that UTF-8 sequences start or go on with. glibc accepts the
// sequences of up to 6 bytes but no overlong forms and no surrogates, the classes follow
// it, so the scripts count like bash on Linux.
var byteClasses = []struct {
	name   string
	ranges [][2]int
}{
	{"c", [][2]int{{0x80, 0xbf}}},
	{"l2", [][2]int{{0xc2, 0xdf}}},
	{"e0", [][2]int{{0xe0, 0xe0}}},
	{"a0", [][2]int{{0xa0, 0xbf}}},
	{"e1", [][2]int{{0xe1, 0xec}, {0xee, 0xef}}},
	{"ed", [][2]int{{0xed, 0xed}}},
	{"x80", [][2]int{{0x80, 0x9f}}},
	{"f0", [][2]int{{0xf0, 0xf0}}},
	{"x90", [][2]int{{0x90, 0xbf}}},
	{"f1", [][2]int{{0xf1, 0xf7}}},
	{"f8", [][2]int{{0xf8, 0xf8}}},
	{"x88", [][2]int{{0x88, 0xbf}}},
	{"f9", [][2]int{{0xf9, 0xfb}}},
	{"fc", [][2]int{{0xfc, 0xfc}}},
	{"x84", [][2]int{{0x84, 0xbf}}},
	{"fd", [][2]int{{0xfd, 0xfd}}},
}

// u8initCode makes the byte classes with one printf, the script itself stays valid UTF-8
func u8initCode() string {
	format := []string{}
	for _, class := range byteClasses {
		bytes := ""
		for _, r := range class.ranges {
			for c := r[0]; c <= r[1]; c++ {
				bytes += fmt.Sprintf("\\%03o", c)
			}
		}
		format = append(format, bytes)
	}

	lines := []string{
		"local L_b",
		"L_u8lo=" + quote(commonChars),
		"L_b=$(printf '" + strings.Join(format, ":") + ":')",
	}
	for _, class := range byteClasses {
		lines = append(lines, "L_u8"+class.name+`="${L_b%%:*}"`, `L_b="${L_b#*:}"`)
	}
	lines = append(lines, "L_u8S= L_u8N=0 L_u8I=0 L_u8R=")

	return strings.Join(lines, "\n")
}

// u8step sets L_q to a ? for each byte of the first character of L_s, an invalid byte is a
// character of its own. It's inlined, a function call for each character is slow.
func u8step(indent string, common bool) string {
	lines := []string{`case "$L_s" in`}
	if common {
		lines = append(lines, `	[$L_u8lo]*) L_q='?' ;;`)
	}
	lines = append(lines,
		`	[$L_u8l2][$L_u8c]*) L_q='??' ;;`,
		`	[$L_u8e0][$L_u8a0][$L_u8c]*|[$L_u8e1][$L_u8c][$L_u8c]*|[$L_u8ed][$L_u8x80][$L_u8c]*) L_q='???' ;;`,
		`	[$L_u8f0][$L_u8x90][$L_u8c][$L_u8c]*|[$L_u8f1][$L_u8c][$L_u8c][$L_u8c]*) L_q='????' ;;`,
		`	[$L_u8f8][$L_u8x88][$L_u8c][$L_u8c][$L_u8c]*|[$L_u8f9][$L_u8c][$L_u8c][$L_u8c][$L_u8c]*) L_q='?????' ;;`,
		`	[$L_u8fc][$L_u8x84][$L_u8c][$L_u8c][$L_u8c][$L_u8c]*|[$L_u8fd][$L_u8c][$L_u8c][$L_u8c][$L_u8c][$L_u8c]*) L_q='??????' ;;`,
		`	*) L_q='?' ;;`,
		`esac`,
	)

	return indent + strings.Join(lines, "\n"+indent)
}

// dropPrefix removes L_p from the front of L_s. A short one is cheaper as a pattern than with
// a call.
func dropPrefix(indent string) string {
	return indent + strings.Join([]string{
		`if [ "${#L_p}" -lt 64 ]; then`,
		`	L_s="${L_s#"$L_p"}"`,
		`else`,
		`	lsh__dropBytes "${#L_p}"`,
		`fi`,
	}, "\n"+indent)
}

func questionMarks(n int) string {
	return strings.Repeat("?", n)
}

func init() {
	// they all exit with 2, like a panic in Go
	register(&shFunc{
		name: "checkIndex",
		code: `if [ "$1" -lt 0 ] || [ "$1" -ge "$2" ]; then
	printf '%s: index out of range [%s] with length %s\n' "$3" "$1" "$2" >&2
	exit 2
fi`,
	})

	register(&shFunc{
		name: "checkSlice",
		code: `if [ "$1" -lt 0 ] || [ "$1" -gt "$2" ] || [ "$2" -gt "$3" ]; then
	printf '%s: slice bounds out of range [%s:%s] with length %s\n' "$4" "$1" "$2" "$3" >&2
	exit 2
fi`,
	})

	register(&shFunc{
		name: "divByZero",
		code: `printf '%s: division by zero\n' "$1" >&2
exit 2`,
	})

	// Strings are UTF-8 and count characters. dash only knows bytes, and busybox counts
	// characters with ${#s} but removes bytes with ${s#?}. So the str helpers work on the
	// bytes of the C locale and decode UTF-8 themselves. A local LC_ALL is exported when
	// LC_ALL is, so these helpers must not run commands.
	register(&shFunc{
		name: "u8init",
		code: u8initCode(),
	})

	// dropBytes removes the first $1 bytes of the caller's L_s. ${s#"$prefix"} would compare
	// the prefix with each shorter one, a fixed number of ? is cheap.
	register(&shFunc{
		name: "dropBytes",
		code: `local L_m="$1" L_q64='` + questionMarks(64) + `'
while [ "$L_m" -ge 64 ]; do
	L_s="${L_s#$L_q64}"
	L_m=$(( L_m - 64 ))
done
while [ "$L_m" -ge 8 ]; do
	L_s="${L_s#????????}"
	L_m=$(( L_m - 8 ))
done
while [ "$L_m" -gt 0 ]; do
	L_s="${L_s#?}"
	L_m=$(( L_m - 1 ))
done`,
	})

	// u8skip removes the first $1 characters of the caller's L_s, the common ones in runs
	register(&shFunc{
		name: "u8skip",
		code: `local L_i="$1" L_p L_q
while [ "$L_i" -gt 0 ]; do
	L_p="${L_s%%[!$L_u8lo]*}"
	if [ "${#L_p}" -ge "$L_i" ]; then
		lsh__dropBytes "$L_i"
		return
	fi
` + dropPrefix("\t") + `
	L_i=$(( L_i - ${#L_p} - 1 ))
` + u8step("\t", false) + `
	L_s="${L_s#$L_q}"
done`,
		uses: []string{"u8init", "dropBytes"},
	})

	// The helpers keep the last string, its length and the rest from a character on, a loop
	// over the characters of a string takes one step for each.
	register(&shFunc{
		name: "strLen",
		code: `local LC_ALL=C L_s="$1" L_p L_q L_n=0
if [ "$1" != "$L_u8S" ]; then
	L_u8S="$1" L_u8N= L_u8I=0 L_u8R="$1"
fi
if [ -n "$L_u8N" ]; then
	L_ret0="$L_u8N"
	return
fi
while :; do
	L_p="${L_s%%[!$L_u8lo]*}"
	L_n=$(( L_n + ${#L_p} ))
	[ "${#L_p}" -lt "${#L_s}" ] || break
` + dropPrefix("\t") + `
` + u8step("\t", false) + `
	L_s="${L_s#$L_q}"
	L_n=$(( L_n + 1 ))
done
L_u8N="$L_n"
L_ret0="$L_n"`,
		uses: []string{"u8init", "dropBytes"},
	})

	// u8at sets the caller's L_s to $1 from its character $2 on, strLen made it the cached
	// string
	register(&shFunc{
		name: "u8at",
		code: `if [ "$2" -lt "$L_u8I" ]; then
	L_u8I=0 L_u8R="$1"
fi
L_s="$L_u8R"
lsh__u8skip $(( $2 - L_u8I ))
L_u8I="$2" L_u8R="$L_s"`,
		uses: []string{"u8skip"},
	})

	// ${s%%"$rest"} only compares the rest with the places before it, ${s%"$rest"} with every
	// shorter end, which is quadratic for repeated text
	register(&shFunc{
		name: "strIndex",
		code: `local LC_ALL=C L_s L_q
lsh__strLen "$1"
lsh__checkIndex "$2" "$L_ret0" "$3"
lsh__u8at "$1" "$2"
` + u8step("", true) + `
L_ret0="${L_s%%"${L_s#$L_q}"}"`,
		uses: []string{"strLen", "checkIndex", "u8at"},
	})

	// Removing the end costs about its length squared with %, and the length of the result
	// times the length of the end with %%, for repeated text
	register(&shFunc{
		name: "strSlice",
		code: `local LC_ALL=C L_s L_t
lsh__strLen "$1"
lsh__checkSlice "$2" "$3" "$L_ret0" "$4"
lsh__u8at "$1" "$2"
L_t="$L_s"
lsh__u8skip $(( $3 - $2 ))
if [ "${#L_s}" -lt $(( 2 * ( ${#L_t} - ${#L_s} ) )) ]; then
	L_ret0="${L_t%"$L_s"}"
else
	L_ret0="${L_t%%"$L_s"}"
fi`,
		uses: []string{"strLen", "checkSlice", "u8at", "u8skip"},
	})

	// Taking a character off the front copies the rest, so the string is cut into heads of
	// 256 bytes first. A head ends with a whole character: a valid one has at most 5
	// continuation bytes, and the ones after them are invalid on their own.
	register(&shFunc{
		name: "strChars",
		code: `local LC_ALL=C L_s L_r="$1" L_h L_c L_q L_i L_n=0 L_q256='` + questionMarks(256) + `'
while [ -n "$L_r" ]; do
	L_s="$L_r"
	if [ "${#L_r}" -gt 256 ]; then
		L_r="${L_r#$L_q256}"
		L_i=0
		while [ "$L_i" -lt 5 ]; do
			case "$L_r" in
				[$L_u8c]*) L_r="${L_r#?}" ;;
				*) break ;;
			esac
			L_i=$(( L_i + 1 ))
		done
		L_s="${L_s%%"$L_r"}"
	else
		L_r=
	fi
	while [ -n "$L_s" ]; do
` + u8step("\t\t", true) + `
		L_c="${L_s#$L_q}"
		L_h="${L_s%%"$L_c"}"
		eval "E${L_n}_L_ret0=\$L_h"
		L_n=$(( L_n + 1 ))
		L_s="$L_c"
	done
done
N_L_ret0="$L_n"`,
		uses: []string{"u8init"},
	})

	// words sets L_w to the words of the elements of the array $1, for an eval. It's built
	// in parts, adding each word to the whole would copy it every time.
	register(&shFunc{
		name: "words",
		code: `local L_i=0 L_n L_c=
eval "L_n=\$N_$1"
L_w=
while [ "$L_i" -lt "$L_n" ]; do
	L_c="$L_c \"\$E${L_i}_$1\""
	L_i=$(( L_i + 1 ))
	case "$L_i" in
		*00) L_w="$L_w$L_c"; L_c= ;;
	esac
done
L_w="$L_w$L_c"`,
	})

	// arrayCode sets L_w to the code that makes $1 an array of $2 elements, copies of the
	// elements of the array $4 from $5 on, or of the positional parameters from $5 on when
	// $4 is empty. The caller evals it, so locals are its own. $3 is the number of elements
	// that are locals of the caller already, the others become locals. It's empty for a
	// global.
	register(&shFunc{
		name: "arrayCode",
		code: `local L_i L_c
L_w=
if [ -n "$3" ] && [ "$3" -lt "$2" ]; then
	L_i="$3"
	L_c=local
	while [ "$L_i" -lt "$2" ]; do
		L_c="$L_c E${L_i}_$1"
		L_i=$(( L_i + 1 ))
		case "$L_i" in
			*00) L_w="$L_w$L_c"; L_c= ;;
		esac
	done
	L_w="$L_w$L_c; C_$1=$2;"
fi
L_w="$L_w N_$1=$2"
L_i=0
L_c=
while [ "$L_i" -lt "$2" ]; do
	if [ -n "$4" ]; then
		L_c="$L_c E${L_i}_$1=\"\$E$(( L_i + $5 ))_$4\""
	else
		L_c="$L_c E${L_i}_$1=\"\${$(( L_i + $5 ))}\""
	fi
	L_i=$(( L_i + 1 ))
	case "$L_i" in
		*00) L_w="$L_w$L_c"; L_c= ;;
	esac
done
L_w="$L_w$L_c"`,
	})

	// The text never reaches $(( )): a leading 0 means octal there and too many digits wrap
	// around. test reads decimal digits, 19 of them are compared to the int range in two
	// parts that each fit an int. The digits are listed, a range like 0-9 depends on the
	// locale.
	register(&shFunc{
		name: "parseInt",
		code: `local L_s="$1" L_sign="" L_max
case "$L_s" in
	-*) L_sign=-; L_s="${L_s#-}" ;;
	+*) L_s="${L_s#+}" ;;
esac
case "$L_s" in
	""|*[!0123456789]*)
		L_err="\"$1\" is not an int"
		return 1
		;;
esac
L_s="${L_s#"${L_s%%[!0]*}"}"
if [ -z "$L_s" ]; then
	L_ret0=0
	return 0
fi
if [ "${#L_s}" -gt 19 ]; then
	L_err="\"$1\" is out of the int range"
	return 1
fi
if [ "${#L_s}" -eq 19 ]; then
	L_max=854775807
	if [ "$L_sign" = - ]; then
		L_max=854775808
	fi
	if [ "${L_s%?????????}" -gt 9223372036 ] || { [ "${L_s%?????????}" -eq 9223372036 ] && [ "${L_s#??????????}" -gt "$L_max" ]; }; then
		L_err="\"$1\" is out of the int range"
		return 1
	fi
fi
L_ret0="$L_sign$L_s"
return 0`,
	})

	register(&shFunc{
		name: "parseBool",
		code: `case "$1" in
	true|false)
		L_ret0="$1"
		return 0
		;;
esac
L_err="\"$1\" is not a bool"
return 1`,
	})

	register(&shFunc{
		name: "parseInts",
		code: parseElements("parseInt"),
		uses: []string{"parseInt"},
	})

	register(&shFunc{
		name: "parseBools",
		code: parseElements("parseBool"),
		uses: []string{"parseBool"},
	})

	register(&shFunc{
		name: "formatArray",
		code: `local IFS=' '
L_ret0="[$*]"`,
	})

	// fileError sets L_err for a file of std/files that can't be opened, $1 is read,
	// write or append. The reason is the end of the shell's own message when it opens the
	// file again. dash and busybox have words of their own for a missing file and a
	// missing directory, the path tells it.
	register(&shFunc{
		name: "fileError",
		code: `local LC_ALL=C L_m L_p
case "$1" in
	read)
		L_m=$( { : < "$2"; } 2>&1 )
		L_err="can't read $2"
		;;
	write)
		L_m=$( { : >> "$2"; } 2>&1 )
		L_err="can't write $2"
		;;
	*)
		L_m=$( { : >> "$2"; } 2>&1 )
		L_err="can't append to $2"
		;;
esac
if [ -z "$L_m" ]; then
	return 0
fi
L_m="${L_m##*: }"
case "$L_m" in
	"No such file"|"no such file"|"Directory nonexistent"|"nonexistent directory")
		L_m="No such file or directory"
		L_p="$2"
		while :; do
			case "$L_p" in
				*/*) L_p="${L_p%/*}" ;;
				*) break ;;
			esac
			if [ -n "$L_p" ] && [ -e "$L_p" ] && ! [ -d "$L_p" ]; then
				L_m="Not a directory"
				break
			fi
		done
		;;
esac
L_err="$L_err: $L_m"`,
	})

	// The temp dir holds the collected output and the FIFOs of cmd. dash doesn't run the
	// EXIT trap when a signal ends the script, the traps for them do it.
	register(&shFunc{
		name: "cmdInit",
		code: `if [ -n "$L_cmd_dir" ]; then
	return
fi
L_cmd_dir=$(mktemp -d "${TMPDIR:-/tmp}/lush.XXXXXX") || exit 2
L_cmd_seq=0
trap lsh__cmdExit EXIT
trap 'lsh__cmdSignal INT 130' INT
trap 'lsh__cmdSignal TERM 143' TERM
trap 'lsh__cmdSignal HUP 129' HUP`,
		uses: []string{"cmdExit", "cmdSignal"},
	})

	// A job that gets a signal right after its fork, before the shell resets its traps,
	// runs this too. Its copy of L_cmd_fork is set, so it leaves the script's jobs and files
	// alone. $(jobs -p) would run in a subshell, which has no jobs in dash.
	register(&shFunc{
		name: "cmdExit",
		code: `if [ -n "$L_cmd_fork" ]; then
	return
fi
exec 2>/dev/null
local L_p
jobs -p > "$L_cmd_dir/jobs"
while read -r L_p; do
	kill -TERM "$L_p"
done < "$L_cmd_dir/jobs"
rm -rf "$L_cmd_dir"`,
	})

	// cmdSignal ends the script with the signal $1 after cmdExit, $2 is the exit code in
	// case the shell doesn't die of it. In a job, $$ is the script.
	register(&shFunc{
		name: "cmdSignal",
		code: `if [ -n "$L_cmd_fork" ]; then
	exit "$2"
fi
lsh__cmdExit
trap - EXIT "$1"
kill "-$1" "$$"
exit "$2"`,
		uses: []string{"cmdExit"},
	})

	// cmdOpen opens the pipe $2 as fd $1 in the caller's group, which puts the old fd back.
	// busybox catches SIGCHLD, a job that ends while the open waits for the writer makes it
	// fail with EINTR, so it's tried again. command keeps a failing exec from ending the
	// script.
	register(&shFunc{
		name: "cmdOpen",
		code: `local L_n=0
until { eval "command exec $1<\"\$2\""; } 2>/dev/null; do
	L_n=$(( L_n + 1 ))
	if [ "$L_n" -ge 1000 ]; then
		eval "command exec $1<\"\$2\""
		exit 2
	fi
done`,
	})

	// cmdStop stops the procs of a cmd whose body is left early, $1 is the fd of its pipe.
	// The group around the body opens it again for the code after the body.
	register(&shFunc{
		name: "cmdStop",
		code: `local L_fd="$1" L_p
shift
for L_p in "$@"; do
	kill -TERM "$L_p" 2>/dev/null
done
eval "exec $L_fd<&-"
for L_p in "$@"; do
	wait "$L_p" 2>/dev/null
done`,
	})

	register(&shFunc{
		name: "print",
		code: `local IFS=' '
printf '%s' "$*"`,
	})

	register(&shFunc{
		name: "println",
		code: `local IFS=' '
printf '%s\n' "$*"`,
	})

	register(&shFunc{
		name: "eprint",
		code: `lsh__print "$@" >&2`,
		uses: []string{"print"},
	})

	register(&shFunc{
		name: "eprintln",
		code: `lsh__println "$@" >&2`,
		uses: []string{"println"},
	})
}

// parseElements is the code of a helper that parses each element of an array with the
// helper parse into the array L_ret0. Like every array argument, the array comes as its
// length followed by the elements.
func parseElements(parse string) string {
	return `local L_i=0 L_v
shift
for L_v in "$@"; do
	if ! lsh__` + parse + ` "$L_v"; then
		L_err="index $L_i: $L_err"
		return 1
	fi
	eval "E${L_i}_L_ret0=\$L_ret0"
	L_i=$(( L_i + 1 ))
done
N_L_ret0="$L_i"
return 0`
}
