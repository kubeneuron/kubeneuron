#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Pins how deploy/install.sh hands the operator API token to curl when the
# uninstall asks the controller for open incidents: as a request header on
# curl's standard input, never in a file and never in the arguments of a
# command it starts, not in the trace under bash -x, and in no file left
# behind when the check is killed while curl runs. check_open_incidents and
# cluster_read are taken from install.sh unchanged.
# kubectl, curl, mktemp and the printf program are stubs that record their
# arguments; jq and openssl are real.
#
#   hack/test-install-incident-check-token.sh

set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin" "$tmp/state"

fail() {
	echo "test-install-incident-check-token: $*" >&2
	exit 1
}

sed -n '/^cluster_read() ($/,/^)$/p; /^check_open_incidents() ($/,/^)$/p' deploy/install.sh >"$tmp/check.sh"
grep -qx 'cluster_read() (' "$tmp/check.sh" || fail "could not extract cluster_read"
grep -qx 'check_open_incidents() (' "$tmp/check.sh" || fail "could not extract check_open_incidents"
cat >"$tmp/run.sh" <<'RUN'
set -euo pipefail
NAME=kubeneuron NS=kube-neuron root_uid=root-1
source "${BASH_SOURCE%/*}/check.sh"
[[ -z ${ST_XTRACE:-} ]] || set -x
# Match the installer's conditional call. The first poll can run before
# the port-forward has opened its output file.
if check_open_incidents; then exit 0; else exit $?; fi
RUN

# A stand-in value, not a credential.
token=stand-in-operator-token-value
export STAND_IN="$PWD/hack/install-stand-in.sh"

# The cluster is described by these variables:
#   ST_TLS   the installation serves its API over TLS with a CA in a Secret
# Every call is appended to $ST_STATE/calls, one argument per line.
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
T=$ST_STATE
source "$STAND_IN"
{ echo "kubectl"; printf '%s\n' "$@"; echo; } >>"$ST_STATE/calls"
case " $* " in
*" port-forward "*)
	echo "Forwarding from 127.0.0.1:40000 -> 8080"
	exec sleep 30 ;;
*" get kubeneuron kubeneuron -o json "*)
	tls=''
	if [[ ${ST_TLS:-} == 1 ]]; then tls=',"tls":{"publicServerSecretRef":{"name":"api-tls"}}'; fi
	printf '{"metadata":{"name":"kubeneuron","uid":"%s","resourceVersion":"1"},
		"spec":{"namespace":"kube-neuron","notifications":{"operatorAPIToken":{"name":"api-token"}}%s}}\n' \
		"${ST_ROOT_UID:-root-1}" "$tls" ;;
*" get secret api-token -o json "*)
	printf '{"metadata":{"name":"api-token","namespace":"kube-neuron","uid":"token-1","resourceVersion":"2"},
		"data":{"token":"%s"}}\n' "$(printf '%s' "$ST_TOKEN" | openssl base64 -A)"
	exit "${ST_TOKEN_EXIT:-0}" ;;
*" get secret api-tls -o json "*)
	printf '{"metadata":{"name":"api-tls","namespace":"kube-neuron","uid":"tls-1","resourceVersion":"3"},
		"data":{"ca.crt":"%s"}}\n' "$(printf '%s' 'stand-in CA' | openssl base64 -A)"
	exit "${ST_TLS_EXIT:-0}" ;;
*) echo "stub kubectl: unexpected call: $*" >&2; exit 99 ;;
esac
MOCK
# curl keeps what it read on standard input, and lists the files under the
# temporary directory that hold the token while it runs. With ST_CURL_HANG it
# then waits to be killed.
cat >"$tmp/bin/curl" <<'MOCK'
#!/usr/bin/env bash
{ echo "curl"; printf '%s\n' "$@"; echo; } >>"$ST_STATE/calls"
printf '%s\n' "$@" >"$ST_STATE/curl.args"
cat >"$ST_STATE/stdin"
grep -rlF -- "$ST_TOKEN" "$TMPDIR" >"$ST_STATE/files-during" || :
if [[ -n ${ST_CURL_HANG:-} ]]; then
	: >"$ST_STATE/curl-waits"
	exec sleep 30
fi
printf '%s' "${ST_CURL_BODY-[]}"
exit "${ST_CURL_EXIT:-0}"
MOCK
# mktemp on macOS does not read TMPDIR: name the directory for it.
cat >"$tmp/bin/mktemp" <<'MOCK'
#!/usr/bin/env bash
[[ $* == -d ]] || { echo "stub mktemp: unexpected call: $*" >&2; exit 99; }
printf 'mktemp\n\n' >>"$ST_STATE/calls"
exec "$ST_MKTEMP" -d "$TMPDIR/tmp.XXXXXXXXXX"
MOCK
# The printf program: a check that ran it instead of the builtin would put
# the token on its command line.
cat >"$tmp/bin/printf" <<'MOCK'
#!/usr/bin/env bash
{ echo "printf"; builtin printf '%s\n' "$@"; echo; } >>"$ST_STATE/calls"
exec "$ST_PRINTF" "$@"
MOCK
chmod +x "$tmp/bin/kubectl" "$tmp/bin/curl" "$tmp/bin/mktemp" "$tmp/bin/printf"
real_mktemp=$(type -P mktemp)
real_printf=$(type -P printf)

# check [VAR=VALUE...]: runs the check in the temporary directory.
check() {
	ST_TOKEN=$token env "$@" PATH="$tmp/bin:$PATH" TMPDIR="$tmp/t" ST_STATE="$tmp/state" ST_MKTEMP="$real_mktemp" ST_PRINTF="$real_printf" \
		bash "$tmp/run.sh" </dev/null
}

# run CASE [VAR=VALUE...]: runs the check in a fresh temporary directory.
run() {
	local name=$1
	shift
	rm -rf "$tmp/state" "$tmp/t"
	mkdir "$tmp/state" "$tmp/t"
	status=0
	out=$(check "$@" 2>"$tmp/$name.err") || status=$?
}

# expect_token_handling CASE: the header came on standard input only.
expect_token_handling() {
	grep -qx mktemp "$tmp/state/calls" || fail "$1: the check made no temporary directory under TMPDIR"
	[[ -e $tmp/state/stdin ]] || fail "$1: curl was not called"
	[[ ! -s $tmp/state/files-during ]] || fail "$1: while curl ran, a file held the token: $(<"$tmp/state/files-during")"
	if grep -qF -- "$token" "$tmp/state/calls"; then fail "$1: the token is in the arguments of a command"; fi
	[[ $(<"$tmp/state/stdin") == "Authorization: Bearer $token" ]] ||
		fail "$1: curl read $(wc -c <"$tmp/state/stdin") bytes on standard input, want the Authorization header"
	grep -qx -- '@-' "$tmp/state/curl.args" ||
		fail "$1: curl was not told to read the header from standard input"
	if grep -rqF -- "$token" "$tmp/t"; then fail "$1: a file under the temporary directory holds the token"; fi
	[[ -z $(find "$tmp/t" -mindepth 1 -print -quit) ]] || fail "$1: the temporary directory was not removed"
}

run plain
[[ $status == 0 ]] || { cat "$tmp/plain.err" >&2; fail "plain: exit status $status, want 0"; }
[[ $out == '{"unfinished":[],"replaced":[]}' ]] || fail "plain: printed $out"
expect_token_handling plain
grep -qx 'http://127.0.0.1:40000/api/v1/incidents' "$tmp/state/curl.args" ||
	fail "plain: curl did not ask the forwarded port"

run tls ST_TLS=1
[[ $status == 0 ]] || { cat "$tmp/tls.err" >&2; fail "tls: exit status $status, want 0"; }
expect_token_handling tls
grep -qx -- '--cacert' "$tmp/state/curl.args" || fail "tls: curl was not given the CA"
grep -qx 'https://kubeneuron-controller.kube-neuron.svc:40000/api/v1/incidents' "$tmp/state/curl.args" ||
	fail "tls: curl did not ask the controller's TLS name"

# A replacement root or a failed read that still printed the whole Secret
# must stop the check before the token is sent.
run replaced ST_ROOT_UID=root-2
[[ $status == 1 && ! -e $tmp/state/curl.args ]] || fail "replaced: accepted a different installation"
run token-read ST_TOKEN_EXIT=1
[[ $status == 21 && ! -e $tmp/state/curl.args ]] || fail "token-read: accepted a failed Secret read"
run tls-read ST_TLS=1 ST_TLS_EXIT=1
[[ $status == 1 && ! -e $tmp/state/curl.args ]] || fail "tls-read: accepted a failed CA read"

# Require one incident array from a successful request. Even a complete
# array cannot establish that there are no open incidents if curl failed.
expect_list_failure() {
	run "$@"
	[[ $status == 1 ]] || fail "$1: exit status $status, want 1"
	expect_token_handling "$1"
}
expect_list_failure refused ST_CURL_BODY= ST_CURL_EXIT=22
expect_list_failure two-arrays ST_CURL_BODY=$'[]\n[]'
expect_list_failure zero-bytes ST_CURL_BODY=
expect_list_failure null ST_CURL_BODY=null
expect_list_failure null-item ST_CURL_BODY='[null]'
expect_list_failure failed-transfer ST_CURL_BODY='[]' ST_CURL_EXIT=18

# Under bash -x the trace shows the call, and not the token.
run xtrace ST_XTRACE=1
[[ $status == 0 ]] || { cat "$tmp/xtrace.err" >&2; fail "xtrace: exit status $status, want 0"; }
grep -q '^+ check_open_incidents$' "$tmp/xtrace.err" || fail "xtrace: the run was not traced"
if grep -qF -- "$token" "$tmp/xtrace.err"; then fail "xtrace: the trace shows the token"; fi
expect_token_handling xtrace

# A check killed with its process group while curl runs leaves its temporary
# directory, and no file in it holds the token.
rm -rf "$tmp/state" "$tmp/t"
mkdir "$tmp/state" "$tmp/t"
set -m
check ST_CURL_HANG=1 >/dev/null 2>"$tmp/killed.err" &
pid=$!
set +m
for ((i = 0; i < 100; i++)); do
	[[ ! -e $tmp/state/curl-waits ]] || break
	sleep 0.1
done
[[ -e $tmp/state/curl-waits ]] || { kill -KILL -- -"$pid" 2>/dev/null || :; fail "killed: curl was not called within 10s"; }
kill -KILL -- -"$pid"
wait "$pid" 2>/dev/null || :
[[ -n $(find "$tmp/t" -mindepth 1 -print -quit) ]] || fail "killed: the check removed its directory, so it was not killed while curl ran"
if grep -rqF -- "$token" "$tmp/t"; then fail "killed: a file the check left holds the token"; fi
[[ $(<"$tmp/state/stdin") == "Authorization: Bearer $token" ]] || fail "killed: curl did not read the Authorization header on standard input"

echo "test-install-incident-check-token: ok"
