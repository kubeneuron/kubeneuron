#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer writes only after reads it can trust. A read that fails, that
# comes back empty or that is cut off is not taken for an absent object: the
# run stops, names what it could not read and does nothing after it, or waits
# on where it is waiting anyway. A Secret is created, never replaced; the two
# Secrets of the panel's account are completed after a run that stopped
# between them; the cluster roles of an earlier release go only after a read
# that shows whose they are. No generated value reaches the output or a
# command line, also under bash -x. Runs the installer against a kubectl
# stand-in that keeps Secrets, without a cluster.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
jq --version
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin" "$tmp/secrets" "$tmp/alone"
export STAND_IN=$PWD/hack/install-stand-in.sh T=$tmp
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
printf 'kubectl %s\n' "${*//$'\n'/ }" >>"$T/commands"
case " $* " in
*" --dry-run="*|*" --local "*|*" get "*|*" version "*|*" rollout status "*) ;;
*) printf '%s\n' "${*//$'\n'/ }" >>"$T/writes" ;;
esac
# FAIL: the reads that fail, as a pattern for the arguments. FROM and TO: the
# first and the last of them that do. HOW: refused; blank, an empty answer
# with status 0; cut, half of the answer with status 0; hang, a server that did
# not answer within the limit of the read; or words, refused with the text of
# WORDS.
if [[ -n ${FAIL:-} && " $* " == $FAIL ]]; then
	echo read >>"$T/matched"
	matched=$(wc -l <"$T/matched" | tr -d ' ')
	if ((matched >= ${FROM:-1} && matched <= ${TO:-1000})); then
		case ${HOW:-refused} in
		refused) echo "Error from server (Forbidden): stand-in refuses this read" >&2; exit 1 ;;
		hang) echo "Unable to connect to the server: stand-in refuses this read (Client.Timeout exceeded while awaiting headers)" >&2; exit 1 ;;
		words) printf '%s\n' "$WORDS" >&2; exit 1 ;;
		blank) exit 0 ;;
		cut) printf '{"metadata":{"name":"'; exit 0 ;;
		esac
	fi
fi
# The Secret NAME as the cluster has it is $T/secrets/NAME.
case " $* " in
" get crd/"*".kubeneuron.io "*) echo True ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
*" get nodes -o name "*) echo node/a ;;
*" get nodes -l "*" -o name "*) echo node/a ;;
*"range \$i,\$c := "*) printf 0 ;;
# CREATE_FAILS: the server's answer to the create of the installation, which
# somebody else created since the installer looked for it, or which the
# server refuses.
*" create --save-config -f - "*)
	if [[ -n ${CREATE_FAILS:-} ]]; then cat >/dev/null; echo "$CREATE_FAILS" >&2; exit 1; fi
	read_apply >/dev/null ;;
*" apply -f - "*) read_apply >/dev/null ;;
# CLASS: the one StorageClass has this value in the annotation that makes it
# the default, or none has with "none".
" get storageclasses -o json ")
	if [[ -z ${CLASS:-} ]]; then cluster_answer "$@"; exit 0; fi
	object standard "" 'if $class == "none" then . else .metadata.annotations["storageclass.kubernetes.io/is-default-class"] = $class end' \
		--arg class "$CLASS" | list ;;
" -n kube-neuron get secret "*" -o json ")
	[[ -e $T/secrets/$5 ]] || not_found secrets "$5"
	cat "$T/secrets/$5"
	# SOMEBODY: who writes this Secret right after the installer read it.
	[[ ${SOMEBODY:-} != "$5" ]] || jq '.metadata.resourceVersion = "8"' "$T/secrets/$5" >"$T/changed"
	[[ ! -e $T/changed ]] || mv "$T/changed" "$T/secrets/$5" ;;
" -n kube-neuron create -f - ")
	manifest=$(cat)
	name=$(jq -r .metadata.name <<<"$manifest")
	# LOST: the Secret whose create ends without an answer, NOTHING_MADE:
	# and without the Secret. ECHO: the server repeats the request.
	if [[ ${ECHO:-} == "$name" ]]; then
		jq -r '.data[] | ., @base64d' <<<"$manifest" >"$T/refused"
		echo "Error from server: the request $manifest with $(jq -r '.data[] | @base64d' <<<"$manifest") is refused" >&2; exit 1
	fi
	if [[ -e $T/secrets/$name || ${TAKEN:-} == "$name" ]]; then
		echo "Error from server (AlreadyExists): error when creating \"STDIN\": secrets \"$name\" already exists" >&2; exit 1
	fi
	[[ ${LOST:-} == "$name" && -n ${NOTHING_MADE:-} ]] ||
		jq --arg uid "uid-$name" '.metadata += {uid: $uid, resourceVersion: "7"}' <<<"$manifest" >"$T/secrets/$name"
	[[ ${LOST:-} != "$name" ]] || { echo "error: the connection was lost" >&2; exit 1; } ;;
" -n kube-neuron patch secret "*" --type merge --patch-file /dev/stdin ")
	patch=$(cat)
	if [[ ${ECHO:-} == "$5" ]]; then
		jq -r '.data[] | ., @base64d' <<<"$patch" >"$T/refused"
		echo "Error from server: the request $patch with $(jq -r '.data[] | @base64d' <<<"$patch") is refused" >&2; exit 1
	fi
	[[ -e $T/secrets/$5 ]] || not_found secrets "$5"
	[[ $(jq -r '.metadata.uid + "/" + .metadata.resourceVersion' "$T/secrets/$5") == "$(jq -r '.metadata.uid + "/" + .metadata.resourceVersion' <<<"$patch")" ]] ||
		{ echo "Error from server (Conflict): Operation cannot be fulfilled on secrets \"$5\": the object has been modified" >&2; exit 1; }
	jq --argjson patch "$patch" '.data += $patch.data' "$T/secrets/$5" >"$T/patched"
	mv "$T/patched" "$T/secrets/$5"
	[[ ${LOST:-} != "$5" ]] || { echo "error: the connection was lost" >&2; exit 1; } ;;
# GRANTS: the cluster role and the binding of an earlier release exist, with
# the installation as their owner; OTHER_FROM: from this read of the binding
# on, somebody else is. LEGACY: the reason of LegacyControllerRole.
# DELETE_ANSWER: what the server says to the first DELETE_REFUSED deletes of the
# binding; with a NotFound it is gone. Each of them finds it changed: its
# resourceVersion is 7 and one more per refused delete.
" get clusterrole"*" kubeneuron-controller -o json ")
	[[ -n ${GRANTS:-} && ! -e $T/deleted-$2 ]] || not_found "$2s.rbac.authorization.k8s.io" "$3"
	echo read >>"$T/reads-$2"
	owner=uid-kubeneuron
	[[ $2 != clusterrolebinding || $(wc -l <"$T/reads-$2" | tr -d ' ') -lt ${OTHER_FROM:-1000} ]] || owner=uid-somebody
	version=7
	[[ $2 != clusterrolebinding || ! -e $T/reads-delete ]] || version=$((7 + $(wc -l <"$T/reads-delete")))
	object "$3" "" '.metadata.ownerReferences = [{controller: true, uid: $owner}] | .metadata.resourceVersion = $version' \
		--arg owner "$owner" --arg version "$version" ;;
" delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole"*)
	kind=${3#/apis/rbac.authorization.k8s.io/v1/}
	if [[ -n ${DELETE_ANSWER:-} && $kind == clusterrolebindings/* ]]; then
		echo delete >>"$T/reads-delete"
		if (($(wc -l <"$T/reads-delete") <= DELETE_REFUSED)); then
			cat >/dev/null
			[[ $DELETE_ANSWER != *"(NotFound)"* ]] || : >"$T/deleted-clusterrolebinding"
			echo "$DELETE_ANSWER" >&2; exit 1
		fi
	fi
	jq -r '.preconditions | "\(.uid) \(.resourceVersion)"' >"$T/deleted-${kind%s/*}" ;;
" get kubeneuron kubeneuron -o json ")
	[[ -n ${EXISTING:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io kubeneuron
	root '(if $pack == "" then . else .metadata.labels["kubeneuron.io/policy-pack"] = $pack end) |
		if $legacy == "" then . else .status.conditions += [{type: "LegacyControllerRole", status: "True", reason: $legacy}] end |
		if $notifications == "" then . else .spec.notifications = ($notifications | fromjson) end' \
		--arg pack "${PACK:-}" --arg legacy "${LEGACY:-}" --arg notifications "${NOTIFICATIONS:-}" ;;
# Playbooks and policies: HAS_MEMBER is one that an interrupted run made.
*" get gpuplaybooks,gpuremediationpolicies "*)
	[[ -z ${HAS_MEMBER:-} ]] || echo "GPUPlaybook/$HAS_MEMBER install-sh kubeneuron cloud" ;;
*" create --dry-run=client -f "*" -o name ")
	awk '/^kind: / { kind = tolower($2) } /^  name: / { print kind ".kubeneuron.io/" $2; exit }' "$4" ;;
" get gpuplaybooks "*" -o json "|" get gpuremediationpolicies "*" -o json ")
	[[ ${HAS_MEMBER:-} == "$3" ]] || not_found "$2.kubeneuron.io" "$3"
	object "$3" "" '.spec.kubeNeuronRef = "kubeneuron"' ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
real_openssl=$(command -v openssl)
cat >"$tmp/bin/openssl" <<MOCK
#!/usr/bin/env bash
[[ \$1 != rand ]] || { [[ -z \${RAND_FAILS:-} ]] || exit 1; [[ -z \${RAND_BLANK:-} ]] || { echo; exit 0; }; echo "generated-secret-\$RANDOM\$RANDOM"; exit 0; }
exec "$real_openssl" "\$@"
MOCK
cat >"$tmp/bin/htpasswd" <<'MOCK'
#!/usr/bin/env bash
printf 'htpasswd %s\n' "$*" >>"$T/commands"
[[ -z ${HASH_FAILS:-} ]] || exit 1
IFS= read -r password || [[ -n $password ]]
echo ":hash-$(printf '%s' "$password" | cksum | tr ' ' -)"
MOCK
chmod +x "$tmp/bin/"*
# In a directory of its own the installer has no checkout, so no kubeneuronctl
# that was built there. Every run gets a manifest: with exported functions Bash
# 3.2 does not tell the installer its own path, so it finds no checkout.
cp deploy/install.sh "$tmp/alone/install.sh"
{ cat config/default/namespace.yaml; echo ---; cat config/default/operator_deployment.yaml; } >"$tmp/operator.yaml"

# MISSING: a command that this machine does not have.
command() {
	[[ -z ${MISSING:-} || $1 != -v || " $MISSING " != *" $2 "* ]] || return 1
	builtin command "$@"
}
# The installer's sleep moves its clock on instead of waiting.
sleep() { SECONDS=$((SECONDS + ${1%%.*})); }
export -f command sleep

fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
run() { # installs; the environment sets the cluster, which keeps its Secrets
	local status=0 name value
	rm -f "$tmp/root" "$tmp/matched" "$tmp/refused" "$tmp"/reads-* "$tmp"/deleted-*
	: >"$tmp/writes"
	: >"$tmp/commands"
	: >"$tmp/limits"
	# shellcheck disable=SC2086 # BASH_OPTIONS is one option or none
	PATH="$tmp/bin:$PATH" bash ${BASH_OPTIONS:-} "${INSTALLER:-deploy/install.sh}" --manifest "$tmp/operator.yaml" "$@" >"$tmp/out" 2>&1 || status=$?
	# kubectl waits without end for a server that does not answer.
	if grep '^none ' "$tmp/limits" >&2; then fail "a read as JSON has no limit"; fi
	# No generated value, no hash and no base64 of either is printed or is
	# on a command line.
	if grep -Eq 'generated-secret|hash-[0-9]' "$tmp/out" "$tmp/commands"; then fail "a generated value is printed or on a command line"; fi
	for name in "$tmp"/secrets/*; do
		[[ -e $name ]] || continue
		while IFS= read -r value; do
			[[ -n $value ]] || continue
			if grep -Fq -e "$value" "$tmp/out" "$tmp/commands"; then fail "the content of Secret ${name##*/} is printed or on a command line"; fi
		done < <(jq -r '.data[]?' "$name")
	done
	if [[ -e $tmp/refused ]] && grep -Fq -f "$tmp/refused" "$tmp/out" "$tmp/commands"; then fail "a value the server refused is printed or on a command line"; fi
	return "$status"
}
no_secrets() { rm -rf "$tmp/secrets"; mkdir "$tmp/secrets"; }
says() { grep -Fq -- "$1" <(sed $'s/\e\\[[0-9;]*m//g' "$tmp/out") || fail "$2: the output does not say: $1"; }
silent() { if grep -Fq -- "$1" "$tmp/out"; then fail "$2: the output says: $1"; fi; }
key() { jq -r --arg key "$2" '.data[$key] // "" | @base64d' "$tmp/secrets/$1"; }
secret() { # $1 = name, $2 = key, $3 = value, $4 = the label that is missing, "all" for none of them
	local missing=${4:-}
	jq -n --arg name "$1" --arg key "$2" --arg value "$3" --arg missing "$missing" '
		{metadata: {name: $name, namespace: "kube-neuron", uid: "uid-\($name)", resourceVersion: "7", labels: (
			{"kubeneuron.io/installed-by": "install-sh", "kubeneuron.io/installation": "kubeneuron"} |
			if $missing == "all" then {} else del(.[$missing]) end)},
		data: (if $key == "" then {} else {($key): ($value | @base64)} end)}' >"$tmp/secrets/$1"
}
unchanged() { # $1 = case, then the Secrets that are as they were
	local message=$1 name
	shift
	for name; do cmp -s "$tmp/before/$name" "$tmp/secrets/$name" || fail "$message: Secret $name changed"; done
}
before() { rm -rf "$tmp/before"; cp -R "$tmp/secrets" "$tmp/before"; }
absent() { [[ ! -e $tmp/secrets/$1 ]] || fail "$2: Secret $1 was written"; }
stops() { # $1 = case, $2 = what the run says, then the arguments of the run
	local message=$1 text=$2
	shift 2
	if run "$@"; then fail "$message: the installer went on"; fi
	says "$text" "$message"
	silent "KubeNeuron is Ready" "$message"
}
kept="This run does not undo the steps it had already done"
operator=kubeneuron-operator-api-token webhook=kubeneuron-webhook-token users=kubeneuron-panel-users admin=kubeneuron-panel-admin

# Without a command it needs the installer stops before it asks the cluster.
for name in kubectl openssl jq; do
	needs="$name is required"
	[[ $name != jq ]] || needs="jq 1.6 or newer is required"
	for mode in "" --uninstall; do
		MISSING=$name stops "without $name $mode" "$needs" ${mode:+"$mode"}
		[[ ! -s $tmp/commands ]] || fail "the installer called kubectl without $name $mode"
	done
done
# The same with a jq that is too old: jq 1.5 has no @base64d. The one that
# prints nothing for the filter and has no version stands for a broken one.
jq() {
	case ${OLD_JQ:-}:$* in
	1.5:--version) echo jq-1.5; return 0 ;;
	1.5:*@base64d*) echo 'jq: error (at <unknown>): base64d is not a valid format' >&2; return 5 ;;
	broken:--version) return 1 ;;
	broken:*@base64d*) return 0 ;;
	esac
	builtin command jq "$@"
}
export -f jq
for mode in "" --uninstall; do
	for old in 1.5/jq-1.5 "broken/version unknown"; do
		OLD_JQ=${old%%/*} stops "jq ${old%%/*} $mode" "jq 1.6 or newer is required: a filter that needs it failed with the jq on this machine (${old#*/})" ${mode:+"$mode"}
		[[ ! -s $tmp/commands ]] || fail "the installer called kubectl with jq ${old%%/*} $mode"
	done
done
unset -f jq

# A first install, also with bash -x, writes the four Secrets with its labels.
for options in "" -x; do
	no_secrets
	BASH_OPTIONS=$options run || fail "the first install failed (bash $options)"
	for name in "$operator token" "$webhook token" "$admin password"; do
		[[ $(key "${name% *}" "${name#* }") == generated-secret-* ]] || fail "no generated value in Secret ${name% *}"
	done
	[[ $(key "$users" admin) == "hash-$(key "$admin" password | tr -d '\n' | cksum | tr ' ' -)" ]] || fail "the panel's account is not made from the password in $admin"
	for name in "$operator" "$webhook" "$admin" "$users"; do
		[[ $(jq -c .metadata.labels "$tmp/secrets/$name") == '{"kubeneuron.io/installed-by":"install-sh","kubeneuron.io/installation":"kubeneuron"}' ]] ||
			fail "Secret $name does not carry the labels of install.sh"
	done
	[[ $(key "$operator" token) != "$(key "$webhook" token)" ]] || fail "the two tokens are the same"
done
# A re-run keeps all of them.
before
EXISTING=1 run || fail "the re-run failed"
unchanged "a re-run" "$operator" "$webhook" "$admin" "$users"
# A cluster without the namespace: the API server names the namespace, not the
# object that was asked for. Another namespace in that answer says nothing.
no_secrets
touch "$tmp/no-namespace"
run || fail "the first install into a cluster without the namespace failed"
[[ -e $tmp/root && -e $tmp/secrets/$users ]] || fail "the first install into a cluster without the namespace left something out"
no_secrets
touch "$tmp/no-namespace"
if MISSING_NAMESPACE=other run; then fail "the answer about another namespace was taken for an absent operator"; fi
says "Install stopped: could not read Deployment kube-neuron/kubeneuron-operator. This run changed nothing." "the answer about another namespace"
[[ ! -s $tmp/writes ]] || fail "the installer wrote after an answer about another namespace"
rm "$tmp/no-namespace"
# Only the whole last line reports an absence. One that contains the words, or
# ends with them, is a failed read, and so is a report on another object.
refusals=("Error from server (NotFound): secrets \"$users\" not found")
for words in 'namespaces "kube-neuron" not found' "secrets \"$webhook\" not found"; do
	refusals+=("Error from server (Forbidden): access denied: $words"
		"Error from server (Forbidden): access denied: Error from server (NotFound): $words"
		"Error from server (NotFound): $words, or access denied"
		"Error from server (NotFound): $words"$'\nerror: the connection was lost')
done
for words in "${refusals[@]}"; do
	no_secrets
	FAIL=" -n kube-neuron get secret $webhook -o json " FROM=1 TO=1 HOW=words WORDS=$words \
		stops "$words" "Install stopped: could not read Secret kube-neuron/$webhook. $kept"
	absent "$webhook" "$words"
done

# Each read that the next step depends on: refused, empty and cut off. The run
# names it, and the write that depends on it does not happen.
could_not_read() { # $1 = pattern of the read, $2 = which one of them, $3 = what the run names, $4 = the write that must not happen
	local how
	for how in refused blank cut hang; do
		no_secrets
		FAIL=$1 FROM=$2 TO=$2 HOW=$how stops "$3, $how" "Install stopped: could not read $3. $kept, and it did not run this step or the steps after it. Check that kubectl can read it, then run the same command again."
		silent "stand-in refuses" "$3, $how"
		if grep -E -- "$4" "$tmp/writes" >&2; then fail "$3, $how: the installer wrote after it"; fi
	done
}
could_not_read " get namespace kube-neuron -o json " 1 "namespace kube-neuron" "create|patch"
could_not_read " get kubeneuron kubeneuron -o json " 1 "KubeNeuron kubeneuron" "create|patch"
could_not_read " -n kube-neuron get deployment kubeneuron-operator -o json " 3 "Deployment kube-neuron/kubeneuron-operator" "create|patch"
could_not_read " -n kube-neuron get secret $operator -o json " 1 "Secret kube-neuron/$operator" "create -f -|patch secret"
could_not_read " -n kube-neuron get secret $webhook -o json " 1 "Secret kube-neuron/$webhook" "kubeneuron.io"
absent "$webhook" "an unread webhook token"
could_not_read " -n kube-neuron get secret $users -o json " 1 "Secret kube-neuron/$users" "kubeneuron.io"
absent "$admin" "unread panel users"
absent "$users" "unread panel users"
could_not_read " -n kube-neuron get secret $admin -o json " 1 "Secret kube-neuron/$admin" "kubeneuron.io"
absent "$users" "an unread panel password"
could_not_read " get kubeneuron kubeneuron -o json " 2 "KubeNeuron kubeneuron" "create -f /|annotate kubeneuron"
[[ ! -e $tmp/root ]] || fail "the installation was applied although it could not be read"

# An installation that somebody else created after the installer looked for it
# stays as it is: the installer creates, and never applies over it. The same
# stop for a create that the server refuses for another reason.
for answer in 'Error from server (AlreadyExists): error when creating "STDIN": kubeneurons.kubeneuron.io "kubeneuron" already exists' \
	'Error from server (Forbidden): error when creating "STDIN": kubeneurons.kubeneuron.io is forbidden'; do
	no_secrets
	CREATE_FAILS=$answer stops "$answer" "Install stopped: could not create KubeNeuron kubeneuron; the error of kubectl is above. If it says that kubeneuron already exists, it was created after this run looked for it, and this run did not change it. $kept, and it did not run the steps after this one. Check with: kubectl get kubeneuron kubeneuron. If it is there, run the same command again. For any other error, correct what the error names before you run the command again."
	says "$answer" "$answer"
	[[ $(tail -n 1 "$tmp/writes") == "create --save-config -f -" ]] || fail "the installer wrote after a create that failed: $(tail -n 1 "$tmp/writes")"
	EXISTING=1 run || fail "the run after a create that failed ended with an error"
	if grep -F 'create --save-config' "$tmp/writes" >&2; then fail "an installation that is there was created"; fi
done

# The StorageClasses are read for a warning only. The run goes on without that
# read, and says that it does not know.
unread_classes="WARNING: could not read the StorageClasses, so this run does not know whether there is a default one. Without a default StorageClass the SQLite and metrics store PVCs stay Pending. Check with: kubectl get storageclass"
for how in refused blank cut hang; do
	no_secrets
	FAIL=" get storageclasses -o json " HOW=$how run || fail "an unread list of StorageClasses ($how) ended the install"
	says "$unread_classes" "unread StorageClasses, $how"
	silent "no default StorageClass" "unread StorageClasses, $how"
	silent "stand-in refuses" "unread StorageClasses, $how"
done
for class in true none false; do
	no_secrets
	CLASS=$class run || fail "the install with the StorageClass annotation $class failed"
	silent "could not read the StorageClasses" "the StorageClass annotation $class"
	if [[ $class == true ]]; then
		silent "no default StorageClass" "a default StorageClass"
	else
		says "WARNING: no default StorageClass — the SQLite and metrics store PVCs will stay Pending until one exists" "the StorageClass annotation $class"
	fi
done

# The members of the policy pack: of one that an interrupted run left in part,
# and the one that a later release added to it.
member=kubeneuron-cloud-replace
HAS_MEMBER=$member run || fail "an interrupted policy pack was not completed"
says "Resuming interrupted installation of cloud" "an interrupted policy pack"
HAS_MEMBER=$member could_not_read " get gpuplaybooks $member -o json " 1 "gpuplaybook.kubeneuron.io/$member" "create -f /"
[[ ! -e $tmp/root ]] || fail "the installation was applied although a member of its pack could not be read"
member=kubeneuron-cloud-ecc-dbe-history
EXISTING=1 PACK=cloud run || fail "a new policy of the pack was not added"
says "Added gpuremediationpolicy.kubeneuron.io/$member" "a new policy of the pack"
EXISTING=1 PACK=cloud could_not_read " get gpuremediationpolicies $member -o json " 1 "gpuremediationpolicy.kubeneuron.io/$member" "create -f /|annotate kubeneuron"

# The namespace is created where the cluster does not have it, and only there.
NAMESPACES=other run --namespace elsewhere >/dev/null || :
if grep -Fxq 'create namespace elsewhere' "$tmp/writes"; then fail "a namespace that is there was created"; fi

# A Secret that somebody else wrote since the read is not replaced.
for name in "$operator" "$webhook" "$admin" "$users"; do
	no_secrets
	TAKEN=$name stops "$name made since the read" "Install stopped: Secret kube-neuron/$name was created or changed after this run read it, so this run did not write it. $kept."
	absent "$name" "a Secret made since the read"
	[[ ! -e $tmp/root ]] || fail "the installation was applied after a Secret that was made since the read"
	# The outcome of the create is not known: the next run goes on from
	# what is there.
	for nothing in "" 1; do
		no_secrets
		LOST=$name NOTHING_MADE=$nothing stops "$name without an answer" "Install stopped: could not confirm that Secret kube-neuron/$name was created: the create call failed, and the Secret can be there all the same."
		before
		run || fail "the run after an unanswered create of $name failed"
		for kept_secret in "$tmp"/before/*; do
			[[ ! -e $kept_secret ]] || unchanged "the run after an unanswered create" "${kept_secret##*/}"
		done
		[[ -e $tmp/secrets/$users && -e $tmp/secrets/$admin ]] || fail "the run after an unanswered create of $name left out a Secret"
	done
	# A server that repeats the request in its error.
	no_secrets
	ECHO=$name stops "$name repeated by the server" "Install stopped: could not confirm that Secret kube-neuron/$name was created"
	says "<value>" "$name repeated by the server"
done

# No value could be made: nothing is written, least of all an empty Secret.
no_secrets
RAND_FAILS=1 stops "no random value" "Install stopped: could not prepare the content of Secret kube-neuron/$operator, so this run did not write it. $kept."
absent "$operator" "no random value"
RAND_BLANK=1 stops "a blank random value" "Install stopped: could not prepare the content of Secret kube-neuron/$operator, so this run did not write it. $kept."
absent "$operator" "a blank random value"

# A token that an earlier installer left empty is filled, in the Secret that
# was read and nowhere else.
for name in "$operator" "$webhook"; do
	no_secrets
	secret "$name" token ""
	EXISTING=1 run || fail "an empty token in $name was not repaired"
	[[ $(key "$name" token) == generated-secret-* ]] || fail "an empty token in $name is still empty"
	no_secrets
	secret "$name" token $' \n'
	SOMEBODY=$name EXISTING=1 stops "an empty token changed since the read" "Install stopped: Secret kube-neuron/$name was created or changed after this run read it"
	[[ $(key "$name" token) != generated-secret-* ]] || fail "a Secret that changed since the read was filled"
	no_secrets
	secret "$name" token ""
	LOST=$name EXISTING=1 stops "a repair without an answer" "Install stopped: could not confirm that the empty token in Secret kube-neuron/$name was filled: the update call failed, and the token can be there all the same."
	before
	EXISTING=1 run || fail "the run after an unanswered repair failed"
	unchanged "the run after an unanswered repair" "$name"
	no_secrets
	secret "$name" token ""
	ECHO=$name EXISTING=1 stops "a repair repeated by the server" "Install stopped: could not confirm that the empty token"
	no_secrets
	# The operator's token comes first; with one there, this is about $name.
	secret "$operator" token kept-token
	secret "$name" token ""
	RAND_FAILS=1 EXISTING=1 stops "a repair without a value" "Install stopped: could not prepare the content of Secret kube-neuron/$name, so this run did not write it."
	RAND_BLANK=1 EXISTING=1 stops "a repair with a blank value" "Install stopped: could not prepare the content of Secret kube-neuron/$name, so this run did not write it."
	[[ -z $(key "$name" token) ]] || fail "a repair without a value wrote one"
	# One that somebody else made, for all the installer knows, and one without
	# the key are left alone.
	for missing in all kubeneuron.io/installed-by kubeneuron.io/installation key; do
		no_secrets
		if [[ $missing == key ]]; then secret "$name" "" ""; else secret "$name" token "" "$missing"; fi
		before
		EXISTING=1 stops "an empty token ($missing)" "Install stopped: Secret kube-neuron/$name is there, but its key \"token\" is empty or missing."
		unchanged "an empty token ($missing)" "$name"
		# With that Secret deleted, as the line says, the same run completes.
		rm -f "$tmp/secrets/$name"
		EXISTING=1 run || fail "the run after the Secret with an empty token was deleted failed"
		[[ $(key "$name" token) == generated-secret-* ]] || fail "the run after the Secret with an empty token was deleted made no token"
	done
done

# An installation can name another key of the Secret: that one counts, whatever
# is under "token". An empty key in the reference is "token".
for name in "$operator operatorAPIToken" "$webhook webhookToken"; do
	reference=${name#* }
	name=${name% *}
	for spec_key in bearer api.token ""; do
		export NOTIFICATIONS="{\"$reference\":{\"name\":\"$name\",\"key\":\"$spec_key\"}}"
		used=${spec_key:-token}
		no_secrets
		secret "$name" "$used" kept-token all
		before
		EXISTING=1 run || fail "the upgrade with the token of $name under \"$used\" failed"
		unchanged "a token under \"$used\"" "$name"
		no_secrets
		secret "$name" "$used" ""
		EXISTING=1 run || fail "an empty \"$used\" in $name was not repaired"
		[[ $(key "$name" "$used") == generated-secret-* && $(jq -c '.data | keys' "$tmp/secrets/$name") == "[\"$used\"]" ]] ||
			fail "an empty \"$used\" in $name was not filled, or another key was"
		for content in "$used|" "other|value"; do
			no_secrets
			secret "$name" "${content%|*}" "${content#*|}" all
			before
			EXISTING=1 stops "no token under \"$used\" ($content)" "Install stopped: Secret kube-neuron/$name is there, but its key \"$used\" is empty or missing."
			unchanged "no token under \"$used\" ($content)" "$name"
			rm -f "$tmp/secrets/$name"
			EXISTING=1 run || fail "the run after $name without \"$used\" was deleted failed"
			[[ $(key "$name" "$used") == generated-secret-* && $(jq -c '.data | keys' "$tmp/secrets/$name") == "[\"$used\"]" ]] ||
				fail "the run after $name without \"$used\" was deleted made no token under that key"
		done
	done
	# It can name another Secret: the default one is not its token, and stays
	# as it is, with whatever is in it.
	NOTIFICATIONS="{\"$reference\":{\"name\":\"their-own\",\"key\":\"bearer\"}}"
	for content in "token|" "bearer|" "other|value" "|"; do
		no_secrets
		secret "$name" "${content%|*}" "${content#*|}"
		before
		EXISTING=1 run || fail "the upgrade of an installation that names another Secret than $name failed ($content)"
		unchanged "an installation that names another Secret ($content)" "$name"
	done
	no_secrets
	EXISTING=1 run || fail "the upgrade of an installation that names another Secret than $name failed without $name"
	[[ $(key "$name" token) == generated-secret-* ]] || fail "$name was not made for an installation that names another Secret"
done
unset NOTIFICATIONS

# A run that stopped between the panel's two Secrets: the next one makes the
# account from the password that is there, and leaves that password as it is.
no_secrets
HASH_FAILS=1 stops "no hash" "Install stopped: could not make the password hash for Secret kube-neuron/$users: htpasswd failed. This run did not change Secret kube-neuron/$admin"
absent "$users" "no hash"
before
run || fail "the run after one that stopped between the panel's Secrets failed"
unchanged "the run after one that stopped between the panel's Secrets" "$admin" "$operator" "$webhook"
[[ $(key "$users" admin) == "hash-$(key "$admin" password | tr -d '\n' | cksum | tr ' ' -)" ]] || fail "the panel's account is not made from the password that was there"
says "Sign in       admin; the generated password is in Secret $admin" "the run after one that stopped between the panel's Secrets"
# Somebody else's password, one without a value and one without a way to hash
# it: both Secrets stay as they are.
for missing in all kubeneuron.io/installed-by kubeneuron.io/installation; do
	no_secrets
	secret "$admin" password somebody-elses-password "$missing"
	before
	label=$missing
	[[ $missing != all ]] || label=kubeneuron.io/installed-by
	stops "somebody else's $admin ($missing)" "Install stopped: Secret kube-neuron/$admin is there without the label $label="
	unchanged "somebody else's $admin ($missing)" "$admin"
	absent "$users" "somebody else's $admin ($missing)"
done
for content in "password|" "other|value"; do
	no_secrets
	secret "$admin" "${content%|*}" "${content#*|}"
	before
	stops "no password in $admin" "Install stopped: Secret kube-neuron/$admin was made by install.sh, but its key \"password\" is empty or missing"
	unchanged "no password in $admin" "$admin"
	absent "$users" "no password in $admin"
done
no_secrets
secret "$admin" password left-by-an-earlier-run
before
INSTALLER=$tmp/alone/install.sh MISSING="htpasswd kubeneuronctl" stops "$admin without a hasher" \
	"Install stopped: Secret kube-neuron/$admin from an earlier run is there, but neither htpasswd nor kubeneuronctl was found"
unchanged "$admin without a hasher" "$admin"
absent "$users" "$admin without a hasher"
# A first install without a way to hash a password goes on without the account.
no_secrets
INSTALLER=$tmp/alone/install.sh MISSING="htpasswd kubeneuronctl" run || fail "the first install without a hasher failed"
says "NOTE: neither htpasswd nor kubeneuronctl found" "a first install without a hasher"
absent "$admin" "a first install without a hasher"
absent "$users" "a first install without a hasher"
if grep -Fq "$users" "$tmp/root"; then fail "the installation names panel users that are not there"; fi
# Users that are there stay, and the password is not looked for.
no_secrets
secret "$users" somebody "their-own-hash" all
before
run || fail "the install with the panel's users in place failed"
unchanged "the panel's users in place" "$users"
absent "$admin" "the panel's users in place"
grep -Fxq "      name: $users" "$tmp/root" || fail "the installation does not name the panel's users that are in place"

# The wait for Ready goes on over a read that fails, and says so only if the
# last one did.
run_reads() { no_secrets; run; }
for how in refused blank cut hang; do
	FAIL=" get kubeneuron kubeneuron -o json " FROM=3 TO=5 HOW=$how run_reads || fail "a read of the installation that failed for a while ($how) ended the install"
	FAIL=" -n kube-neuron get deployment kubeneuron-controller -o json " TO=3 HOW=$how run_reads || fail "a read of the controller that failed for a while ($how) ended the install"
	no_secrets
	FAIL=" get kubeneuron kubeneuron -o json " FROM=3 HOW=$how stops "Ready, $how" "Could not confirm that KubeNeuron kubeneuron is Ready: the last read of KubeNeuron kubeneuron failed at the end of this run's 5-minute wait."
	silent "did not become Ready" "Ready, $how"
	# The read right after Ready, for the installation's uid.
	no_secrets
	FAIL=" get kubeneuron kubeneuron -o json " FROM=4 TO=4 HOW=$how stops "the read after Ready, $how" "Install stopped: could not read KubeNeuron kubeneuron after it became Ready: the read failed, or the object is no longer there. $kept, and it did not run the steps after this one."
	for name in kubeneuron-operator kubeneuron-controller; do
		# The operator is read three times before this wait.
		from=1
		[[ $name != kubeneuron-operator ]] || from=4
		no_secrets
		FAIL=" -n kube-neuron get deployment $name -o json " FROM=$from HOW=$how stops "$name, $how" "Could not confirm that deployment/$name in kube-neuron finished rolling out: the last read of Deployment kube-neuron/$name failed at the end of this run's 5-minute wait."
		silent "has not finished rolling out" "$name, $how"
	done
done

# The cluster role and the binding of an earlier release go once the operator
# says that nothing needs them, each as the read right before showed it.
no_secrets
GRANTS=1 LEGACY=EarlierReleaseBinding run || fail "the install with the cluster roles of an earlier release failed"
for kind in clusterrolebinding clusterrole; do
	says "deleted $kind/kubeneuron-controller, which an earlier release of the operator made for the controller" "the cluster roles of an earlier release"
	[[ $(cat "$tmp/deleted-$kind") == "uid-kubeneuron-controller 7" ]] || fail "the delete of $kind is not for the object that was read"
done
# The reads of a wait have a limit of 5 seconds, so that a server that does not
# answer holds up the end of the wait by seconds; every other read has one of 30.
limits_are() { # $1 = arguments of the read, then the limits of these reads in their order
	local read=$1
	shift
	[[ $(sed -n "s/^\([^ ]*\) $read -o json\$/\1/p" "$tmp/limits" | tr '\n' ' ') == "$* " ]] ||
		{ cat "$tmp/limits" >&2; fail "the limits of \"$read\" are not $*"; }
}
# Whether it is there, twice; the wait for Ready; its uid; LegacyControllerRole;
# observability.
limits_are "get kubeneuron kubeneuron" 30s 30s 5s 30s 5s 5s
# Its arguments, before each step that needs them; its rollout; the summary.
limits_are "-n kube-neuron get deployment kubeneuron-operator" 30s 30s 30s 5s 30s
limits_are "-n kube-neuron get deployment kubeneuron-controller" 5s
limits_are "-n kube-neuron get secret $users" 30s
grants_stay() { if grep -F 'delete --raw' "$tmp/writes" >&2; then fail "$1: a cluster role of an earlier release was deleted"; fi; }
for how in refused blank cut hang; do
	# The read of the reason fails to the end: they stay, and the run goes on.
	# Before the wait the installation is read four times.
	GRANTS=1 LEGACY=EarlierReleaseBinding FAIL=" get kubeneuron kubeneuron -o json " FROM=5 TO=28 HOW=$how run ||
		fail "an unread LegacyControllerRole ($how) ended the install"
	says "kept clusterrolebinding/kubeneuron-controller clusterrole/kubeneuron-controller, which an earlier release of the operator made for the controller: the last read of the LegacyControllerRole condition of KubeNeuron kubeneuron failed" "an unread LegacyControllerRole ($how)"
	grants_stay "an unread LegacyControllerRole ($how)"
	# For a while only: they go.
	GRANTS=1 LEGACY=EarlierReleaseBinding FAIL=" get kubeneuron kubeneuron -o json " FROM=5 TO=7 HOW=$how run ||
		fail "a LegacyControllerRole that was unread for a while ($how) ended the install"
	says "deleted clusterrole/kubeneuron-controller" "a LegacyControllerRole that was unread for a while ($how)"
	# The first read of a grant and the one right before its delete.
	for from in 1 2; do
		GRANTS=1 LEGACY=EarlierReleaseBinding FAIL=" get clusterrolebinding kubeneuron-controller -o json " FROM=$from HOW=$how stops "an unread binding ($from, $how)" \
			"Install stopped: could not read clusterrolebinding kubeneuron-controller, so this run did not delete it. $kept, and it did not run the steps after this one."
		grants_stay "an unread binding ($from, $how)"
	done
done
GRANTS=1 LEGACY=EarlierReleaseBinding OTHER_FROM=2 run || fail "a binding with a new owner ended the install"
says "kept clusterrolebinding/kubeneuron-controller: its owner changed after this run read it" "a binding with a new owner"
[[ ! -e $tmp/deleted-clusterrolebinding ]] || fail "a binding with a new owner was deleted"
# What the server says to the delete. A binding that changed since its read is
# read again and deleted as that read shows it, three times at most; one that is
# gone is done; anything else stops the run, before the cluster role.
conflict='Error from server (Conflict): Operation cannot be fulfilled on clusterrolebindings.rbac.authorization.k8s.io "kubeneuron-controller": the object has been modified'
deletes() { [[ $(grep -c "^delete --raw .*/$1s/kubeneuron-controller " "$tmp/writes") == "$2" ]] || fail "$3: not $2 deletes of the $1"; }
export GRANTS=1 LEGACY=EarlierReleaseBinding
for refused in 1 2; do
	DELETE_ANSWER=$conflict DELETE_REFUSED=$refused run || fail "a binding that changed $refused times ended the install"
	deletes clusterrolebinding $((refused + 1)) "a binding that changed $refused times"
	[[ $(cat "$tmp/deleted-clusterrolebinding") == "uid-kubeneuron-controller $((7 + refused))" ]] ||
		fail "the last delete of a binding that changed $refused times is not for the object that was read last"
	says "deleted clusterrolebinding/kubeneuron-controller, which" "a binding that changed $refused times"
	says "deleted clusterrole/kubeneuron-controller, which" "a binding that changed $refused times"
done
DELETE_ANSWER=$conflict DELETE_REFUSED=3 stops "a binding that changed 3 times" "Install stopped: clusterrolebinding/kubeneuron-controller was changed between this run's read of it and its delete, 3 times in a row, so this run did not delete it. $kept. Run the same command again. If it stops here again, see what keeps changing it: kubectl get clusterrolebinding kubeneuron-controller -o yaml --show-managed-fields"
deletes clusterrolebinding 3 "a binding that changed 3 times"
deletes clusterrole 0 "a binding that changed 3 times"
DELETE_ANSWER='Error from server (NotFound): clusterrolebindings.rbac.authorization.k8s.io "kubeneuron-controller" not found' DELETE_REFUSED=1 run ||
	fail "a binding that was gone by its delete ended the install"
deletes clusterrolebinding 1 "a binding that was gone by its delete"
silent "deleted clusterrolebinding" "a binding that was gone by its delete"
says "deleted clusterrole/kubeneuron-controller, which" "a binding that was gone by its delete"
for answer in 'Error from server (Forbidden): clusterrolebindings.rbac.authorization.k8s.io "kubeneuron-controller" is forbidden' 'error: the connection was lost'; do
	DELETE_ANSWER=$answer DELETE_REFUSED=1 stops "$answer" "Install stopped: could not confirm that clusterrolebinding/kubeneuron-controller was deleted: the delete call failed, and the error of kubectl is above. $kept. Check with: kubectl get clusterrolebinding kubeneuron-controller. Correct what the error names, then run the same command again."
	says "$answer" "$answer"
	deletes clusterrolebinding 1 "$answer"
	deletes clusterrole 0 "$answer"
done
unset GRANTS LEGACY
GRANTS=1 LEGACY=Other run || fail "another reason of LegacyControllerRole ended the install"
says "the operator has not bound the controller to the cluster roles of this release yet" "another reason of LegacyControllerRole"
grants_stay "another reason of LegacyControllerRole"

echo "install.sh writes only after reads it can trust: OK"
