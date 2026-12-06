#!/usr/bin/env bash
# INF-777: prove a resumed daily commission trace equals a full one before
# the daily job keeps its state from day to day.
#
#   inf777-resume-proof.sh start     pick three validators, copy their saved
#                                    traces and start the dry runs
#   inf777-resume-proof.sh compare   compare each resumed run with its full run
#   inf777-resume-proof.sh testdb    on a throwaway Postgres, show an in-place
#                                    tax_failed_tx_fees rewrite refuses a resume
#
# The saved traces come from the hardened daily run for DAY (default
# 2026-12-07), so start runs once that Job has finished and the index has
# passed AS_OF (DAY + 1). Both runs of each validator are dry runs of the daily
# generation for AS_OF: the resumed one reads a private copy of its DAY trace,
# the full one an empty state directory. Neither writes a version, a trace or
# anything in the database. They differ only in Run.ComputedAt and
# Evidence.Resume; compare checks every other byte.
#
# Validators: the one of the two largest (first line of shard lists 1 and 2)
# with the smaller saved trace, the smallest trace whose traced wallets include
# one the INF-781 fee correction listed to walk again, and the smallest trace
# left. Validator and wallet addresses stay in private files on the flows
# volume; the output names traces only by their 24-hex state directory.
set -euo pipefail

CTX=${CTX:-bryanlabs}
NS=apps
DAY=${DAY:-2026-12-07}
AS_OF=${AS_OF:-$(date -u -d "$DAY +1 day" +%F)}
SHARDS=${SHARDS:-/flows/shards-20261205}
FEE_FIX=${FEE_FIX:-fee-outcome-correct-write-20261206}
PARALLEL=${PARALLEL:-6}
PY_IMAGE=python:3.12-alpine@sha256:dbb1970cc04ce7d381c65efe8309c0c03d463e5b35c88f14d721796ad24cfbfd
PG_IMAGE=postgres:16-alpine@sha256:16bc17c64a573ef34162af9298258d1aec548232985b33ed7b1eac33ba35c229
OLD_DIGEST=sha256:9cd23655d606a2b1ec7cf53c55f8c9c1d910237663e01679fefa802a93a49868
REPO=$(cd "$(dirname "$0")/.." && pwd)
MARK=${XDG_CACHE_HOME:-$HOME/.cache}/inf777-proof-dir
k() { kubectl --context "$CTX" "$@"; }
mask() { sed -E 's/cosmos(valoper)?1[a-z0-9]{20,}/ADDR/g'; }
die() { echo "inf777-proof: $*" >&2; exit 1; }

cronjob() { k -n "$NS" get cronjob cosmos-tax-sdk-flows-daily -o json; }

# podspec NAME IMAGE SCRIPT [volumes] [mounts] [env] (JSON lists): a one-shot
# pod with the daily job's identity, node, volumes and security context.
podspec() {
	cronjob | jq --arg name "$1" --arg image "$2" --arg script "$3" \
		--argjson vols "${4:-[]}" --argjson mounts "${5:-[]}" --argjson env "${6:-[]}" --arg day "$DAY" --arg asof "$AS_OF" '
	  .spec.jobTemplate.spec.template as $t |
	  {apiVersion: "v1", kind: "Pod",
	   metadata: {name: $name, namespace: "apps",
	     labels: ($t.metadata.labels + {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"})},
	   spec: ($t.spec | .restartPolicy = "Never" | .volumes = ([.volumes[] | select(.name == "flows")] + $vols) |
	     .containers = [(.containers[0] | .name = "proof" | .image = $image |
	       .command = ["/bin/sh", "-c", $script] | .args = [] |
	       .env = ([{name: "DAY", value: $day}, {name: "AS_OF", value: $asof}] + $env) |
	       .resources = {requests: {cpu: "100m", memory: "256Mi"}, limits: {cpu: "2", memory: "8Gi"}} |
	       .volumeMounts = ([.volumeMounts[] | select(.name == "flows")] + $mounts))])}'
}

# runpod NAME IMAGE SCRIPT [volumes] [mounts] [env]: run a one-shot pod, print its log
# masked, delete it, and fail when it failed.
runpod() {
	local name=$1
	podspec "$@" | k create -f - >/dev/null # rule-exempt: INF-777 resume proof one-shot pod, deleted below
	local phase=""
	for _ in $(seq 1 720); do
		phase=$(k -n "$NS" get pod "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)
		case $phase in Succeeded|Failed) break ;; esac
		sleep 5
	done
	k -n "$NS" logs "$name" 2>&1 | mask
	k -n "$NS" delete pod "$name" --wait=false >/dev/null
	[ "$phase" = Succeeded ] || die "pod $name ended $phase"
}

# The pod side of start: pick, copy, lay out the proof directory. Prints the
# proof directory, and per pick its role, state directory, trace size and how
# many traced wallets the fee correction named.
SELECT_SH='set -eu
umask 077
src=/flows/state-daily-$DAY
[ -d "$src" ] || { echo "no saved traces for $DAY"; exit 1; }
w=$(find /repair -maxdepth 4 -name wallets.txt -path "*/$FEE_FIX/*" | head -1)
[ -s "$w" ] || { echo "no wallets.txt under $FEE_FIX"; exit 1; }
p=/flows/proof/inf777-$STAMP
mkdir -p /flows/proof
chmod 700 /flows/proof
mkdir "$p"
case $(stat -c %a "$p") in 700|2700) ;; *) echo "proof directory is not private"; exit 1 ;; esac
cand=$p/candidates
: > "$cand"
for m in /flows/runs/$DAY/s*/attempt-*/manifest.json; do
  d=${m%/manifest.json}
  v=$(grep -oE "\"Validator\":\"cosmosvaloper1[a-z0-9]+\"" "$m" | head -1 | cut -d\" -f4)
  [ -n "$v" ] || continue
  r=$(printf %s "$v" | sha256sum | cut -c1-24)
  f=$src/$r/$DAY.state
  [ -f "$f" ] || continue
  hits=$(zcat "$d/evidence.json.gz" | grep -oE "\"Address\":\"cosmos1[a-z0-9]{38,59}\",\"Hop\":" | cut -d\" -f4 | sort -u | grep -cFxf "$w" || true)
  echo "$(stat -c %s "$f") $hits $r $v" >> "$cand"
done
sort -u -k3,3 "$cand" | sort -n > "$cand.sorted"
mv "$cand.sorted" "$cand"
[ -s "$cand" ] || { echo "no validator has a saved trace and a capture"; exit 1; }
big=""
for s in 1 2; do
  v=$(head -1 "$SHARDS/s$s.txt")
  l=$(awk -v v="$v" "\$4 == v" "$cand")
  [ -n "$l" ] || continue
  if [ -z "$big" ] || [ "${l%% *}" -lt "${big%% *}" ]; then big=$l; fi
done
[ -n "$big" ] || { echo "neither of the two largest has a saved trace"; exit 1; }
fee=$(awk -v b="$(echo "$big" | cut -d" " -f3)" "\$2 > 0 && \$3 != b" "$cand" | head -1)
[ -n "$fee" ] || { echo "no saved trace reached a wallet the fee correction named"; exit 1; }
small=$(awk -v b="$(echo "$big" | cut -d" " -f3)" -v f="$(echo "$fee" | cut -d" " -f3)" "\$3 != b && \$3 != f" "$cand" | head -1)
[ -n "$small" ] || { echo "no third saved trace"; exit 1; }
n=0
for pick in "large|$big" "fee|$fee" "small|$small"; do
  n=$((n + 1))
  role=${pick%%|*}; l=${pick#*|}
  set -- $l
  echo "$role" > "$p/role$n"
  printf %s "$4" > "$p/v$n"
  mkdir "$p/state-resume-$n" "$p/state-full-$n" "$p/dry-resume-$n" "$p/dry-full-$n" "$p/inputs-resume-$n" "$p/inputs-full-$n"
  cp -a "$src/$3" "$p/state-resume-$n/"
  [ ! -d "$src/labels" ] || cp -a "$src/labels" "$p/state-resume-$n/"
  sha256sum "$src/$3/$DAY.state" | cut -c1-64 > "$p/prior$n"
  (cd "$p" && find "state-resume-$n" "state-full-$n" -type f | LC_ALL=C sort | xargs -r sha256sum) > "$p/before$n"
  echo "pick $n $role state=$3 trace_bytes=$1 fee_wallets=$2"
done
rm "$cand"
echo "proof_dir $p"'

# The pod side of one dry run: index i runs pick (i/2)+1, even indexes resume.
RUN_SH='set -eu
umask 077
i=$JOB_COMPLETION_INDEX
n=$((i / 2 + 1))
if [ $((i % 2)) -eq 0 ]; then mode=resume; else mode=full; fi
p=$PROOF
case $(cat "$p/role$n") in
  large) cpu=4; prefetch=16; gomem=60 ;;
  *) cpu=2; prefetch=8; gomem=36 ;;
esac
for d in "$p/state-$mode-$n" "$p/dry-$mode-$n" "$p/inputs-$mode-$n"; do
  case $(stat -c %a "$d") in 700|2700) ;; *) echo "$d is not private"; exit 1 ;; esac
done
export GOMAXPROCS=$cpu GOMEMLIMIT=${gomem}GiB PGAPPNAME=cosmos-tax-sdk-flows-proof-$mode-$n
export PGOPTIONS="-c max_parallel_workers_per_gather=0 -c work_mem=32MB -c lock_timeout=1000 -c statement_timeout=900000 -c client_connection_check_interval=1000"
echo "pick $n $mode as-of $AS_OF"
exec nice -n 15 /usr/local/bin/taxledger --commission-flows --chain=mainnet \
  --commission-flows-from=2024-03-21 --commission-as-of="$AS_OF" --commission-max-hops=10 \
  --commission-build="$BUILD" \
  --commission-validators="$(cat "$p/v$n")" \
  --commission-private-profile=/flows/base/profile.json \
  --commission-private-profile-sha256=53da2904e3a6893e92745b1db9766b356da09042f52ec5384d0beb11a46aa913 \
  --commission-source-corrections=/flows/base/source-corrections.json \
  --commission-source-corrections-sha256=ade534f8e5f78bd9dc9c52945d0116059e36496d3a4394f09143a3670c659f6b \
  --commission-daily-inputs-dir="$p/inputs-$mode-$n" --commission-state-dir="$p/state-$mode-$n" \
  --commission-dry-run-dir="$p/dry-$mode-$n" \
  --commission-read-snapshot-timeout=900s --commission-archive-config=/archive/probe.toml \
  --commission-shared-history-mib=3072 --commission-workers=1 --commission-wallet-prefetch=$prefetch \
  --commission-archive-rate=8 --commission-archive-ahead=8'

# The pod side of compare. A run differs from its pair only in
# Run.ComputedAt and Evidence.Resume; both are cut from the raw bytes, after
# the parsed document shows they are exactly those fields, and the rest must
# be the same bytes.
COMPARE_PY='
import gzip, hashlib, json, os, re, sys
p = os.environ["PROOF"]
ok = True
def cut(raw):
    doc = json.loads(raw)
    stamp = doc["Run"]["ComputedAt"]
    resume = doc["Evidence"].get("Resume")
    out = raw
    c = re.compile(rb",\"ComputedAt\":\"" + re.escape(stamp.encode()) + rb"\"")
    if len(c.findall(out)) != 1:
        raise SystemExit("ComputedAt is not unique")
    out = c.sub(b"", out)
    if resume is not None:
        r = re.compile(rb",\"Resume\":\{[^{}]*\}")
        if len(r.findall(out)) != 1:
            raise SystemExit("Resume is not unique")
        out = r.sub(b"", out)
    left = json.loads(out)
    doc["Run"].pop("ComputedAt")
    doc["Evidence"].pop("Resume", None)
    if left != doc:
        raise SystemExit("cutting the two fields changed something else")
    return out, resume, doc
for n in (1, 2, 3):
    role = open(f"{p}/role{n}").read().strip()
    runs = {}
    for mode in ("resume", "full"):
        d = f"{p}/dry-{mode}-{n}"
        files = [f for f in os.listdir(d) if f.endswith(".json.gz")]
        if len(files) != 1:
            print(f"pick {n} {role}: {mode} run wrote {len(files)} results")
            ok = False
            break
        raw = gzip.open(os.path.join(d, files[0])).read().rstrip(b"\n")
        runs[mode] = (raw,) + cut(raw)
    if len(runs) != 2:
        continue
    (rr, rcut, rres, rdoc), (fr, fcut, fres, fdoc) = runs["resume"], runs["full"]
    prior = open(f"{p}/prior{n}").read().strip()
    resumed = (bool(rres) and not rres.get("Refused") and rres.get("PriorAsOf") == os.environ["DAY"]
               and rres.get("PriorSHA256") == prior)
    full = not (fres or {}).get("PriorAsOf") and not (fres or {}).get("PriorSHA256")
    same = rcut == fcut
    rs, fs = rdoc["Run"]["Status"], fdoc["Run"]["Status"]
    rn, fn = len(rdoc["Rows"] or []), len(fdoc["Rows"] or [])
    shown = json.dumps({k: v for k, v in (rres or {}).items() if k != "PriorSHA256"})
    print(f"pick {n} {role}: status={rs}/{fs} rows={rn}/{fn}"
          f" bytes={len(rr)}/{len(fr)} masked_sha256={hashlib.sha256(rcut).hexdigest()[:16]}/{hashlib.sha256(fcut).hexdigest()[:16]}"
          f" identical={same} resumed={resumed} full_traced={full}")
    print(f"  resume evidence: {shown}")
    if not full:
        print("  the full run resumed a saved trace")
    if not same:
        for i, (a, b) in enumerate(zip(rcut, fcut)):
            if a != b:
                print(f"  first difference at masked byte {i}")
                break
        else:
            print(f"  one is a prefix of the other")
    now = []
    for mode in ("resume", "full"):
        for r, _, fs in os.walk(f"{p}/state-{mode}-{n}"):
            for f in fs:
                path = os.path.join(r, f)
                with open(path, "rb") as fh:
                    sum = hashlib.file_digest(fh, "sha256").hexdigest()
                now.append(sum + "  " + os.path.relpath(path, p))
    before = open(f"{p}/before{n}").read().split("\n")
    untouched = sorted(now, key=lambda l: l[66:].encode()) == [l for l in before if l]
    if not untouched:
        print("  a dry run changed its state directory")
    ok = ok and same and resumed and full and untouched
print("PROOF PASSED" if ok else "PROOF FAILED")
sys.exit(0 if ok else 1)'

# jobspec NAME PROOF BUILD < cronjob: the dry runs as one indexed Job with the
# daily job's pod template, image, node and limits.
jobspec() {
	jq --arg name "$1" --arg script "$RUN_SH" --arg proof "$2" --arg build "$3" \
		--arg asof "$AS_OF" --argjson par "$PARALLEL" '
	  .spec.jobTemplate.spec as $j |
	  {apiVersion: "batch/v1", kind: "Job",
	   metadata: {name: $name, namespace: "apps",
	     labels: {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"}},
	   spec: ($j | .completions = 6 | .parallelism = $par | .completionMode = "Indexed" |
	     .template.metadata.labels += {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"} |
	     .template.spec.containers[0].command = ["/bin/sh", "-c", $script] |
	     .template.spec.containers[0].args = [] |
	     .template.spec.containers[0].env = ([.template.spec.containers[0].env[] | select(.name != "JOB_NAME")] +
	       [{name: "PROOF", value: $proof}, {name: "BUILD", value: $build}, {name: "AS_OF", value: $asof}]) |
	     .template.spec.volumes = [.template.spec.volumes[] | select(.name != "lists")] |
	     .template.spec.containers[0].volumeMounts = [.template.spec.containers[0].volumeMounts[] | select(.name != "lists")])}'
}

proofdir() {
	[ -n "${PROOF:-}" ] || PROOF=$(cat "$MARK" 2>/dev/null || true)
	[ -n "$PROOF" ] || die "set PROOF to the proof_dir start printed"
}

start() {
	local cj image build daily minute
	cj=$(cronjob)
	image=$(jq -r '.spec.jobTemplate.spec.template.spec.containers[0].image' <<<"$cj")
	build=${image##*@}
	[ "$build" != "$OLD_DIGEST" ] || die "the CronJob still runs the 12123ed image, whose saved traces lack the hardened marks"
	minute=$(($(date -u -d "$DAY 08:30" +%s) / 60))
	daily=cosmos-tax-sdk-flows-daily-$minute
	local st
	st=$(k -n "$NS" get job "$daily" -o json 2>/dev/null) || die "Job $daily for $DAY does not exist yet"
	[ "$(jq -r '.spec.template.spec.containers[0].image' <<<"$st")" = "$image" ] || die "Job $daily did not run the CronJob's current image"
	[ "$(jq -r '.status.active // 0' <<<"$st")" = 0 ] || die "Job $daily is still running"
	echo "daily $daily: succeeded=$(jq -r '.status.succeeded // 0' <<<"$st") failed=$(jq -r '.status.failed // 0' <<<"$st")"
	[ "$(date -u +%s)" -ge "$(($(date -u -d "$AS_OF" +%s) + 3600))" ] || die "the index has not passed $AS_OF by an hour yet"
	if k -n "$NS" get jobs -l cosmos-tax.bryanlabs.net/job=flows-proof -o json | jq -e '[.items[] | select((.status.active // 0) > 0)] | length > 0' >/dev/null; then
		die "a proof Job is already running"
	fi
	STAMP=$(date -u +%Y%m%d%H%M%S)
	local vols mounts script out
	vols='[{"name":"repair","persistentVolumeClaim":{"claimName":"cosmos-tax-sdk-repair-backup"}}]'
	mounts='[{"name":"repair","mountPath":"/repair","readOnly":true}]'
	script="STAMP=$STAMP SHARDS=$SHARDS FEE_FIX=$FEE_FIX; $SELECT_SH"
	out=$(runpod "inf777-proof-select-$STAMP" "$image" "$script" "$vols" "$mounts")
	echo "$out"
	PROOF=$(sed -n 's/^proof_dir //p' <<<"$out")
	[ -n "$PROOF" ] || die "select printed no proof directory"
	mkdir -p "$(dirname "$MARK")"
	echo "$PROOF" > "$MARK"
	local name=cosmos-tax-sdk-flows-proof-${STAMP:4:8}
	jobspec "$name" "$PROOF" "$build" <<<"$cj" | k create -f - # rule-exempt: INF-777 resume proof dry runs, write nothing to the database
	echo "started Job $name; proof directory $PROOF"
	echo "next: $0 compare (after kubectl -n apps wait --for=condition=complete job/$name)"
}

compare() {
	proofdir
	local image
	image=$PY_IMAGE
	runpod "inf777-proof-compare-$(date -u +%H%M%S)" "$image" 'exec python3 -I -c "$COMPARE_PY"' '[]' '[]' \
		"$(jq -n --arg py "$COMPARE_PY" --arg proof "$PROOF" '[{name: "COMPARE_PY", value: $py}, {name: "PROOF", value: $proof}]')"
}

testdb() (
	pod=inf777-proof-testpg-$(date -u +%H%M%S)
	pf=""
	port=$((20000 + RANDOM % 20000))
	cat <<EOF | k create -f - >/dev/null # rule-exempt: throwaway test Postgres for the INF-777 refusal test, deleted on exit
apiVersion: v1
kind: Pod
metadata: {name: $pod, namespace: agents, labels: {app: $pod}}
spec:
  restartPolicy: Never
  securityContext: {runAsUser: 70, runAsGroup: 70, fsGroup: 70, runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: pg
    image: $PG_IMAGE
    env: [{name: POSTGRES_USER, value: test}, {name: POSTGRES_PASSWORD, value: test}, {name: POSTGRES_DB, value: test}, {name: PGDATA, value: /data/pg}]
    resources: {requests: {cpu: 500m, memory: 1Gi}, limits: {cpu: "2", memory: 4Gi}}
    securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
    readinessProbe: {exec: {command: [pg_isready, -U, test]}, periodSeconds: 2}
    volumeMounts: [{name: data, mountPath: /data}, {name: run, mountPath: /var/run/postgresql}]
  volumes: [{name: data, emptyDir: {sizeLimit: 4Gi}}, {name: run, emptyDir: {}}]
EOF
	trap '[ -z "$pf" ] || kill "$pf" 2>/dev/null || true; k -n agents delete pod "$pod" --wait=false >/dev/null' EXIT
	k -n agents wait --for=condition=Ready "pod/$pod" --timeout=180s >/dev/null
	timeout 900 kubectl --context "$CTX" -n agents port-forward "pod/$pod" "$port:5432" >/dev/null 2>&1 &
	pf=$!
	sleep 3
	(cd "$REPO" && COSMOS_TAX_TEST_DSN="postgres://test:test@127.0.0.1:$port/test?sslmode=disable" CGO_ENABLED=0 \
		timeout 600 go test ./taxapi/ -count=1 -v -run 'TestFlowResumeInPlaceRewritesPostgres$') 2>&1 |
		grep -v 'abci_query attempt' | mask
)

case ${1:-} in
start) start ;;
compare) compare ;;
testdb) testdb ;;
*) sed -n '2,24p' "$0"; exit 2 ;;
esac
