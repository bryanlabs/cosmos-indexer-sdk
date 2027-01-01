#!/usr/bin/env bash
# INF-777: prove a resumed daily commission trace equals a full one before
# the daily job keeps its state from day to day.
#
#   inf777-resume-proof.sh start     pick three validators, copy their saved
#                                    traces and start the dry runs (launch)
#   inf777-resume-proof.sh launch    create the six dry-run Jobs one at a time
#                                    as the flows memory budget allows
#   inf777-resume-proof.sh compare   compare each resumed run with its full run
#   inf777-resume-proof.sh ladder a|b|m|c|d  the same proof on priors it makes
#                                    itself (see ladder), rung by rung
#   ANSWERS=1 inf777-resume-proof.sh ladder a|b|m|c|d  the same ladder for INF-799:
#                                    the incremental run reads the answers its
#                                    prior run saved, and the full run starts
#                                    beside it, without them. Set IMAGE
#                                    to the build under test. VERIFY=1 also
#                                    reads every reused answer from the index
#   inf777-resume-proof.sh testdb    on a throwaway Postgres, show an in-place
#                                    tax_failed_tx_fees rewrite refuses a resume
#
# The saved traces come from the daily runs for DAY (default 2026-12-07),
# so start runs once that Job has finished and the index has
# passed AS_OF (DAY + 1). Both runs of each validator are dry runs of the daily
# generation for AS_OF: the resumed one reads a private copy of its DAY trace,
# the full one an empty state directory. Neither writes a version, a trace or
# anything in the database. They differ only in Run.ComputedAt and
# Evidence.Resume; compare checks every other byte.
#
# Memory: every proof pod carries the daily job's memory gate and budget
# label, so the daily shards and the proof together never hold more than the
# gate's 90 GiB of limits. Each dry run is its own Job with memory request
# equal to limit, sized to the cap of the daily shard whose list holds its
# validator (about 1.3 times that shard's measured peak), and GOMEMLIMIT at
# 80% of it. A pod waiting in the gate still holds its request on the node,
# so launch creates a run only when its cap fits beside every flows pod that
# exists, waiting ones included, and never queues one behind them.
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
BUDGET_GIB=${BUDGET_GIB:-90}
RERUN_OF=${RERUN_OF:-cosmos-tax-sdk-flows-daily-29943870}
LAUNCH_HOURS=${LAUNCH_HOURS:-30}
SEL_DAY=${SEL_DAY:-2026-12-09}
SMALL=${SMALL:-4}
PY_IMAGE=python:3.12-alpine@sha256:dbb1970cc04ce7d381c65efe8309c0c03d463e5b35c88f14d721796ad24cfbfd
PG_IMAGE=postgres:16-alpine@sha256:16bc17c64a573ef34162af9298258d1aec548232985b33ed7b1eac33ba35c229
OLD_DIGEST=sha256:9cd23655d606a2b1ec7cf53c55f8c9c1d910237663e01679fefa802a93a49868
ANSWERS=${ANSWERS:-}
VERIFY=${VERIFY:-}
[ -z "$VERIFY" ] || [ -n "$ANSWERS" ] || { echo "inf777-proof: VERIFY needs ANSWERS=1" >&2; exit 1; }
REPO=$(cd "$(dirname "$0")/.." && pwd)
MARK=${XDG_CACHE_HOME:-$HOME/.cache}/inf777-proof-dir
PLAN=${XDG_CACHE_HOME:-$HOME/.cache}/inf777-proof-plan
k() { kubectl --context "$CTX" "$@"; }
mask() { sed -E 's/cosmos(valoper)?1[a-z0-9]{20,}/ADDR/g'; }
die() { echo "inf777-proof: $*" >&2; exit 1; }

cronjob() { k -n "$NS" get cronjob cosmos-tax-sdk-flows-daily -o json; }

# The gate's pieces of the pod template: its init container, ServiceAccount
# token volume, script and scratch space, kept on every proof pod.
GATE_VOLS='["flows", "gate-script", "gate-api", "gate-tmp"]'

# podspec NAME IMAGE SCRIPT [volumes] [mounts] [env] (JSON lists): a one-shot
# pod with the daily job's identity, node, volumes, security context and
# memory gate, holding POD_MEM (default 1Gi) as request and limit.
podspec() {
	cronjob | jq --arg name "$1" --arg image "$2" --arg script "$3" --arg mem "${POD_MEM:-1Gi}" \
		--argjson vols "${4:-[]}" --argjson mounts "${5:-[]}" --argjson env "${6:-[]}" --arg day "$DAY" --arg asof "$AS_OF" \
		--argjson keep "$GATE_VOLS" '
	  .spec.jobTemplate.spec.template as $t |
	  {apiVersion: "v1", kind: "Pod",
	   metadata: {name: $name, namespace: "apps",
	     labels: ($t.metadata.labels + {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"})},
	   spec: ($t.spec | .restartPolicy = "Never" | .volumes = ([.volumes[] | select(.name as $v | $keep | index($v))] + $vols) |
	     .containers = [(.containers[0] | .name = "proof" | .image = $image |
	       .command = ["/bin/sh", "-c", $script] | .args = [] |
	       .env = ([{name: "DAY", value: $day}, {name: "AS_OF", value: $asof}] + $env) |
	       .resources = {requests: {cpu: "100m", memory: $mem}, limits: {cpu: "2", memory: $mem}} |
	       .volumeMounts = ([.volumeMounts[] | select(.name == "flows")] + $mounts))])}'
}

# runpod NAME IMAGE SCRIPT [volumes] [mounts] [env]: run a one-shot pod, print its log
# masked, delete it when it succeeded, and fail (keeping the pod) when it did not.
runpod() {
	local name=$1
	podspec "$@" | k create -f - >/dev/null # rule-exempt: INF-777 resume proof one-shot pod, deleted below when it succeeds
	local phase=""
	for _ in $(seq 1 "${RUNPOD_POLLS:-720}"); do
		phase=$(k -n "$NS" get pod "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)
		case $phase in Succeeded|Failed) break ;; esac
		sleep 5
	done
	k -n "$NS" logs "$name" -c proof 2>&1 | mask
	[ "$phase" = Succeeded ] || die "pod $name ended ${phase:-unknown}; kept for its log"
	k -n "$NS" delete pod "$name" --wait=false >/dev/null
}

# gib QUANTITY: a whole-Gi memory quantity as a number of GiB.
gib() { [[ $1 =~ ^[0-9]+Gi$ ]] || die "memory $1 is not whole Gi"; echo "${1%Gi}"; }

# budget_used: GiB of memory limits held by the pods the gate counts (every
# Running or Pending flows-budget pod, waiting ones included, and the reruns).
budget_used() {
	{
		k -n "$NS" get pods -l cosmos-tax.bryanlabs.net/flows-budget=daily -o json
		k -n "$NS" get pods -l "cosmos-tax.bryanlabs.net/rerun-of=$RERUN_OF" -o json
	} | jq -s '
	  def b: if . == null then 0
	    elif test("^[0-9]+Gi$") then (.[:-2] | tonumber) * 1073741824
	    elif test("^[0-9]+Mi$") then (.[:-2] | tonumber) * 1048576
	    elif test("^[0-9]+$") then tonumber
	    else error("unknown quantity \(.)") end;
	  [.[].items[]] | unique_by(.metadata.uid) |
	  map(select(.status.phase == "Running" or .status.phase == "Pending") |
	    [.spec.containers[] | (.resources.limits.memory // .resources.requests.memory) | b] | add) |
	  (add // 0) / 1073741824 | ceil'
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
  s=10
  for k in 1 2 3 4 5 6 7 8 9; do
    if grep -qxF "$4" "$SHARDS/s$k.txt"; then s=$k; break; fi
  done
  echo "$s" > "$p/shard$n"
  mkdir "$p/state-resume-$n" "$p/state-full-$n" "$p/dry-resume-$n" "$p/dry-full-$n" "$p/inputs-resume-$n" "$p/inputs-full-$n"
  cp -a "$src/$3" "$p/state-resume-$n/"
  [ ! -d "$src/labels" ] || cp -a "$src/labels" "$p/state-resume-$n/"
  sha256sum "$src/$3/$DAY.state" | cut -c1-64 > "$p/prior$n"
  (cd "$p" && find "state-resume-$n" "state-full-$n" -type f | LC_ALL=C sort | xargs -r sha256sum) > "$p/before$n"
  echo "pick $n $role shard=$s state=$3 trace_bytes=$1 fee_wallets=$2"
done
rm "$cand"
echo "proof_dir $p"'

# The pod side of ladder: rank every validator with a saved trace for SEL_DAY
# (any recent day, used only to size the picks) and lay out a proof directory
# for SMALL small picks, the fee pick, four medium picks and two large ones.
# No saved trace is copied: each pick's prior run makes its own.
LADDER_SH='set -eu
umask 077
src=/flows/state-daily-$SEL_DAY
[ -d "$src" ] || { echo "no saved traces for $SEL_DAY"; exit 1; }
w=/dev/null
if [ -z "$ANSWERS" ]; then
  w=$(find /repair -maxdepth 4 -name wallets.txt -path "*/$FEE_FIX/*" | head -1)
  [ -s "$w" ] || { echo "no wallets.txt under $FEE_FIX"; exit 1; }
fi
p=/flows/proof/inf777-ladder-$STAMP
[ -z "$ANSWERS" ] || p=/flows/proof/inf799-answers-$STAMP
mkdir -p /flows/proof
chmod 700 /flows/proof
mkdir "$p"
case $(stat -c %a "$p") in 700|2700) ;; *) echo "proof directory is not private"; exit 1 ;; esac
cand=$p/candidates
: > "$cand"
for m in /flows/runs/$SEL_DAY/s*/attempt-*/manifest.json; do
  d=${m%/manifest.json}
  v=$(grep -oE "\"Validator\":\"cosmosvaloper1[a-z0-9]+\"" "$m" | head -1 | cut -d\" -f4)
  [ -n "$v" ] || continue
  r=$(printf %s "$v" | sha256sum | cut -c1-24)
  f=$src/$r/$SEL_DAY.state
  [ -f "$f" ] || continue
  hits=$(zcat "$d/evidence.json.gz" | grep -oE "\"Address\":\"cosmos1[a-z0-9]{38,59}\",\"Hop\":" | cut -d\" -f4 | sort -u | grep -cFxf "$w" || true)
  echo "$(stat -c %s "$f") $hits $r $v" >> "$cand"
done
sort -u -k3,3 "$cand" | sort -n > "$cand.sorted"
mv "$cand.sorted" "$cand"
total=$(wc -l < "$cand")
[ "$total" -ge 10 ] || { echo "only $total validators have a saved trace and a capture"; exit 1; }
big=""
for s in 1 2; do
  v=$(head -1 "$SHARDS/s$s.txt")
  l=$(awk -v v="$v" "\$4 == v" "$cand")
  [ -n "$l" ] || continue
  if [ -z "$big" ] || [ "${l%% *}" -lt "${big%% *}" ]; then big=$l; fi
done
[ -n "$big" ] || { echo "neither of the two largest has a saved trace"; exit 1; }
used=" $(echo "$big" | cut -d" " -f3) "
picks=$p/picks
: > "$picks"
take() { echo "$1|$2|$3" >> "$picks"; used="$used$(echo "$3" | cut -d" " -f3) "; }
if [ -z "$ANSWERS" ]; then
  fee=$(awk -v u="$used" "\$2 > 0 && index(u, \" \" \$3 \" \") == 0" "$cand" | head -1)
  [ -n "$fee" ] || { echo "no saved trace reached a wallet the fee correction named"; exit 1; }
  take b fee "$fee"
fi
i=0
while [ "$i" -lt "$SMALL" ]; do
  l=$(awk -v u="$used" "index(u, \" \" \$3 \" \") == 0" "$cand" | head -1)
  take a small "$l"
  i=$((i + 1))
done
for q in 50 75 88 92; do
  rung=b
  [ "$q" -lt 80 ] || rung=m
  l=$(awk -v u="$used" "index(u, \" \" \$3 \" \") == 0" "$cand" | sed -n "$((total * q / 100))p")
  [ -n "$l" ] || l=$(awk -v u="$used" "index(u, \" \" \$3 \" \") == 0" "$cand" | tail -1)
  take $rung medium "$l"
done
# The largest validator of the fourth list traces in about half the time of
# the one above.
l=$(awk -v v="$(head -1 "$SHARDS/s4.txt")" "\$4 == v" "$cand")
[ -z "$l" ] || take c large "$l"
take d large "$big"
n=0
while IFS="|" read -r rung role l; do
  n=$((n + 1))
  set -- $l
  echo "$role" > "$p/role$n"
  printf %s "$4" > "$p/v$n"
  s=10
  for k in 1 2 3 4 5 6 7 8 9; do
    if grep -qxF "$4" "$SHARDS/s$k.txt"; then s=$k; break; fi
  done
  for m in prior resume full; do mkdir "$p/dry-$m-$n" "$p/inputs-$m-$n"; done
  mkdir "$p/state-resume-$n" "$p/state-full-$n"
  echo "pick $n rung=$rung $role shard=$s state=$3 trace_bytes=$1 fee_wallets=$2"
done < "$picks"
rm "$cand" "$picks"
df -h /flows | tail -1
echo "proof_dir $p"'

# The pod side of one dry run: run index i runs pick (i/2)+1, even indexes
# resume. GOMEMLIMIT comes from the Job, at 80% of the pod's memory limit.
RUN_SH='set -eu
umask 077
n=$RUN_PICK
mode=$RUN_MODE
p=$PROOF
case $(cat "$p/role$n") in
  large) cpu=4; prefetch=16 ;;
  *) cpu=2; prefetch=8 ;;
esac
# The prior run makes the trace the resumed run starts from: a dry run of the
# day before, keeping its state in the resumed run'"'"'s state directory.
asof=$AS_OF state=$p/state-$mode-$n keep=""
if [ "$mode" = prior ]; then asof=$PRIOR_AS_OF state=$p/state-resume-$n keep=--commission-dry-run-keep-state; fi
for d in "$state" "$p/dry-$mode-$n" "$p/inputs-$mode-$n"; do
  case $(stat -c %a "$d") in 700|2700) ;; *) echo "$d is not private"; exit 1 ;; esac
done
kept=--commission-state-dir=$state
# The full run never touches the saved answers.
if [ -n "$ANSWERS" ] && [ "$mode" != full ]; then kept=--commission-answers-dir=$state; fi
if [ -n "$VERIFY" ] && [ "$mode" = resume ]; then keep=--commission-answers-verify; fi
echo "GOMEMLIMIT=$GOMEMLIMIT"
export GOMAXPROCS=$cpu PGAPPNAME=cosmos-tax-sdk-flows-proof-$mode-$n
export PGOPTIONS="-c max_parallel_workers_per_gather=0 -c work_mem=32MB -c lock_timeout=1000 -c statement_timeout=900000 -c client_connection_check_interval=1000"
echo "pick $n $mode as-of $asof"
nice -n 15 /usr/local/bin/taxledger --commission-flows --chain=mainnet \
  --commission-flows-from=2024-03-21 --commission-as-of="$asof" --commission-max-hops=10 \
  --commission-build="$BUILD" \
  --commission-validators="$(cat "$p/v$n")" \
  --commission-private-profile=/flows/base/profile.json \
  --commission-private-profile-sha256=53da2904e3a6893e92745b1db9766b356da09042f52ec5384d0beb11a46aa913 \
  --commission-source-corrections=/flows/base/source-corrections.json \
  --commission-source-corrections-sha256=ade534f8e5f78bd9dc9c52945d0116059e36496d3a4394f09143a3670c659f6b \
  --commission-daily-inputs-dir="$p/inputs-$mode-$n" "$kept" \
  --commission-dry-run-dir="$p/dry-$mode-$n" $keep \
  --commission-read-snapshot-timeout=900s --commission-archive-config=/archive/probe.toml \
  --commission-shared-history-mib=3072 --commission-workers=1 --commission-wallet-prefetch=$prefetch \
  --commission-archive-rate=8 --commission-archive-ahead=8
[ "$mode" = prior ] || exit 0
r=$(printf %s "$(cat "$p/v$n")" | sha256sum | cut -c1-24)
f=$state/$r/$asof.state
if [ -n "$ANSWERS" ]; then f=$(find "$state/$asof" -name "*.answers" -type f | head -1); fi
[ -f "$f" ] || { echo "the prior run kept no trace (it did not pass)"; exit 1; }
sha256sum "$f" | cut -c1-64 > "$p/prior$n"
# The full run may still be running; its state directory must stay empty,
# so only the resumed run'"'"'s state is recorded.
(cd "$p" && find "state-resume-$n" -type f | LC_ALL=C sort | xargs -r sha256sum) > "$p/before$n"
echo "pick $n prior kept $(stat -c %s "$f") bytes"'

# The pod side of compare. A resumed run differs from its full run only in
# when it ran and in which database snapshot it read: Run.ComputedAt,
# Evidence.Resume (removed, since a full run may omit it), each label's
# CreatedAt and each receipt's Snapshot.
# taxflowcompare streams both files, blanks exactly those values and checks
# every other byte, naming the first differing field. The small pick is also
# checked the original way, as whole parsed documents, and both methods must
# agree.
COMPARE_PY=$(cat <<'PY'
import gzip, hashlib, json, os, subprocess, sys
p = os.environ["PROOF"]
ok = True
refused = []
def blank(doc):
    doc["Run"]["ComputedAt"] = None
    ev = doc["Evidence"]
    ev.pop("Resume", None)
    for l in ev.get("Labels") or []:
        if "CreatedAt" in l:
            l["CreatedAt"] = None
    for k in ("SourceCorrectionReads", "PrivateProjections"):
        for r in ev.get(k) or []:
            if "Snapshot" in r:
                r["Snapshot"] = None
    return doc
for n in [int(x) for x in os.environ.get("PICKS", "1 2 3").split()]:
    role = open(f"{p}/role{n}").read().strip()
    runs = {}
    for mode in ("resume", "full"):
        d = f"{p}/dry-{mode}-{n}"
        files = [f for f in os.listdir(d) if f.endswith(".json.gz")]
        if len(files) != 1:
            print(f"pick {n} {role}: {mode} run wrote {len(files)} results")
            ok = False
            break
        runs[mode] = os.path.join(d, files[0])
    if len(runs) != 2:
        continue
    out = subprocess.run(["/tools/taxflowcompare", runs["resume"], runs["full"]], capture_output=True, text=True)
    if out.returncode not in (0, 3):
        print(f"pick {n} {role}: compare failed: {out.stderr.strip()}")
        ok = False
        continue
    v = json.loads(out.stdout)
    same = v["Identical"] and out.returncode == 0
    rres = v["A"].get("Resume") or {}
    fres = v["B"].get("Resume") or {}
    prior = open(f"{p}/prior{n}").read().strip()
    resumed = (bool(rres) and not rres.get("Refused") and rres.get("PriorAsOf") == os.environ["DAY"]
               and rres.get("PriorSHA256") == prior)
    full = not fres.get("PriorAsOf") and not fres.get("PriorSHA256")
    if os.environ.get("ANSWERS"):
        got = rres.get("Answers") or {}
        resumed = os.environ["DAY"] in (got.get("Prior") or []) and bool(got.get("Reused"))
        full = full and not fres.get("Answers")
    shown = json.dumps({k: x for k, x in rres.items() if k != "PriorSHA256"})
    print(f"pick {n} {role}: status={v['A']['Status']}/{v['B']['Status']}"
          f" bytes={v['A']['InputBytes']}/{v['B']['InputBytes']} masked_sha256={v['A']['SHA256'][:16]}/{v['B']['SHA256'][:16]}"
          f" identical={same} resumed={resumed} full_traced={full}")
    print(f"  blanked: resume {json.dumps(v['A']['Masked'], sort_keys=True)} full {json.dumps(v['B']['Masked'], sort_keys=True)}")
    print(f"  resume evidence: {shown}")
    if not full:
        print("  the full run resumed a saved trace")
    if not same and v.get("First"):
        f = v["First"]
        print(f"  first difference at masked byte {f['Offset']}: {f['PathA']} / {f['PathB']}")
        print(f"    resume: {f['ContextA']}")
        print(f"    full:   {f['ContextB']}")
    if role == "small":
        whole = blank(json.load(gzip.open(runs["resume"]))) == blank(json.load(gzip.open(runs["full"])))
        print(f"  whole-document check: identical={whole}")
        if whole != same:
            print("  the two compare methods disagree")
            ok = False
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
    if same and full and untouched and not resumed and role == "large" and (rres.get("Refused") or "").startswith("a stop decision changed"):
        # A stop that depends on the trace window (a wide distributor) can
        # change as the window grows; the engine then refuses the resume and
        # traces in full, which is what it must do. Said apart, not passed.
        refused.append(f"pick {n} large refused ({rres['Refused']}); its full trace fallback is identical")
    ok = ok and same and resumed and full and untouched
print("PROOF PASSED" if ok else "PROOF FAILED")
for r in refused:
    print(r)
sys.exit(0 if ok else 1)
PY
)

# jobspec NAME PROOF BUILD PICK MODE MEM_GI CPU IMAGE PRIOR_AS_OF < cronjob:
# one dry run as its own Job with the daily job's pod template, node and
# memory gate, the plan's image, memory request equal to limit (MEM_GI) and
# GOMEMLIMIT at 80% of it.
jobspec() {
	jq --arg name "$1" --arg script "$RUN_SH" --arg proof "$2" --arg build "$3" \
		--arg asof "$AS_OF" --arg pick "$4" --arg mode "$5" --argjson mem "$6" --arg cpu "$7" \
		--arg image "$8" --arg prior "$9" --arg answers "$ANSWERS" --arg verify "$VERIFY" '
	  .spec.jobTemplate.spec as $j |
	  {apiVersion: "batch/v1", kind: "Job",
	   metadata: {name: $name, namespace: "apps",
	     labels: {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"}},
	   spec: ($j | .completions = 1 | .parallelism = 1 | .completionMode = "Indexed" | .backoffLimitPerIndex = 0 |
	     .template.metadata.labels += {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"} |
	     .template.spec.containers[0].image = $image |
	     .template.spec.containers[0].command = ["/bin/sh", "-c", $script] |
	     .template.spec.containers[0].args = [] |
	     .template.spec.containers[0].env = ([.template.spec.containers[0].env[] | select(.name != "JOB_NAME" and .name != "INDEX_OFFSET" and .name != "GOMEMLIMIT")] +
	       [{name: "PROOF", value: $proof}, {name: "BUILD", value: $build}, {name: "AS_OF", value: $asof},
	        {name: "RUN_PICK", value: $pick}, {name: "RUN_MODE", value: $mode}, {name: "PRIOR_AS_OF", value: $prior}, {name: "ANSWERS", value: $answers}, {name: "VERIFY", value: $verify}, {name: "GOMEMLIMIT", value: "\($mem * 1024 * 8 / 10 | floor)MiB"}]) |
	     .template.spec.containers[0].resources = {requests: {cpu: "500m", memory: "\($mem)Gi"}, limits: {cpu: $cpu, memory: "\($mem)Gi"}} |
	     .template.spec.volumes = [.template.spec.volumes[] | select(.name != "lists")] |
	     .template.spec.containers[0].volumeMounts = [.template.spec.containers[0].volumeMounts[] | select(.name != "lists")])}'
}

# jobstate NAME: succeeded, failed, running or missing.
jobstate() {
	local j
	j=$(k -n "$NS" get job "$1" -o json 2>/dev/null) || { echo missing; return 0; }
	jq -r 'if (.status.succeeded // 0) > 0 then "succeeded"
	  elif (.status.failed // 0) > 0 or any(.status.conditions[]?; .type == "Failed" and .status == "True") then "failed"
	  else "running" end' <<<"$j"
}

proofdir() {
	[ -n "${PROOF:-}" ] || PROOF=$(cat "$MARK" 2>/dev/null || true)
	[ -n "$PROOF" ] || die "set PROOF to the proof_dir start printed"
}

# shardcap I: the memory limit, in GiB, of the daily CronJob that runs shard I
# (1 to 9 their own CronJobs, 10 the original name).
shardcap() {
	local cj=cosmos-tax-sdk-flows-daily
	[ "$1" = 10 ] || cj=$cj-s$1
	gib "$(k -n "$NS" get cronjob "$cj" -o jsonpath='{.spec.jobTemplate.spec.template.spec.containers[0].resources.limits.memory}')"
}

start() {
	local cj image build minute st j
	cj=$(cronjob)
	image=$(jq -r '.spec.jobTemplate.spec.template.spec.containers[0].image' <<<"$cj")
	build=${image##*@}
	[ "$build" != "$OLD_DIGEST" ] || die "the CronJob still runs the 12123ed image, whose saved traces lack the hardened marks"
	# DAY's traces come from ten Jobs, each named by the minute its own
	# CronJob's schedule falls on DAY (UTC): shards 1 to 9 from their own
	# CronJobs (or reruns under those names) and shard 10 from the original,
	# whose shard 10 index must have finished.
	for j in s1 s2 s3 s4 s5 s6 s7 s8 s9 ""; do
		local sched hm daily
		sched=$(k -n "$NS" get cronjob "cosmos-tax-sdk-flows-daily${j:+-$j}" -o jsonpath='{.spec.schedule}')
		[[ $sched =~ ^([0-9]+)\ ([0-9]+)\ \*\ \*\ \*$ ]] || die "CronJob ${j:-shard 10} has a schedule this script cannot place on a day: $sched"
		hm=$(printf '%02d:%02d' "${BASH_REMATCH[2]}" "${BASH_REMATCH[1]}")
		minute=$(($(date -u -d "$DAY $hm" +%s) / 60))
		daily=cosmos-tax-sdk-flows-daily${j:+-$j}-$minute
		st=$(k -n "$NS" get job "$daily" -o json 2>/dev/null) || die "Job $daily for $DAY does not exist yet"
		[ "$(jq -r '.spec.template.spec.containers[0].image' <<<"$st")" = "$image" ] || die "Job $daily did not run the CronJob's current image"
		[ "$(jq -r '.status.active // 0' <<<"$st")" = 0 ] || die "Job $daily is still running"
		if [ -n "$j" ]; then
			[ "$(jq -r '.status.succeeded // 0' <<<"$st")" -ge 1 ] || die "Job $daily did not succeed"
		else
			jq -e '(.status.completedIndexes // "") | split(",") | any(. == "9" or (test("-") and (split("-") | (.[0] | tonumber) <= 9 and (.[1] | tonumber) >= 9)))' <<<"$st" >/dev/null ||
				die "Job $daily did not finish shard 10"
		fi
		echo "daily $daily: succeeded=$(jq -r '.status.succeeded // 0' <<<"$st") failed=$(jq -r '.status.failed // 0' <<<"$st")"
	done
	[ "$(date -u +%s)" -ge "$(($(date -u -d "$AS_OF" +%s) + 3600))" ] || die "the index has not passed $AS_OF by an hour yet"
	if k -n "$NS" get jobs -l cosmos-tax.bryanlabs.net/job=flows-proof -o json | jq -e '[.items[] | select((.status.active // 0) > 0)] | length > 0' >/dev/null; then
		die "a proof Job is already running"
	fi
	STAMP=$(date -u +%Y%m%d%H%M%S)
	local vols mounts script out
	vols='[{"name":"repair","persistentVolumeClaim":{"claimName":"cosmos-tax-sdk-repair-backup"}}]'
	mounts='[{"name":"repair","mountPath":"/repair","readOnly":true}]'
	script="STAMP=$STAMP SHARDS=$SHARDS FEE_FIX=$FEE_FIX; $SELECT_SH"
	# Its grep holds a whole evidence line, which runs to gigabytes, so it keeps
	# the old one-shot limit.
	out=$(POD_MEM=${SELECT_MEM:-8Gi} runpod "inf777-proof-select-$STAMP" "$image" "$script" "$vols" "$mounts")
	echo "$out"
	PROOF=$(sed -n 's/^proof_dir //p' <<<"$out")
	[ -n "$PROOF" ] || die "select printed no proof directory"
	mkdir -p "$(dirname "$MARK")"
	echo "$PROOF" > "$MARK"
	# The plan: one line per dry run (Job name, run index, memory GiB, CPU),
	# the longest first: each pick's full run, then its resumed run, large
	# pick first.
	local n role shard mem cpu name=cosmos-tax-sdk-flows-proof-${STAMP:4:8}
	{
		echo "proof $PROOF"
		echo "build $build"
		echo "image $image"
		for n in 1 2 3; do
			read -r role shard < <(sed -n "s/^pick $n \([a-z]*\) shard=\([0-9]*\) .*/\1 \2/p" <<<"$out")
			[ -n "$shard" ] || die "select printed no shard for pick $n"
			mem=$(shardcap "$shard")
			cpu=2
			[ "$role" != large ] || cpu=4
			echo "run $name-${n}f $n full $mem $cpu -"
			echo "run $name-${n}r $n resume $mem $cpu -"
		done
	} > "$PLAN"
	grep '^run ' "$PLAN"
	launch
}

# launch: create the plan's dry-run Jobs that do not exist yet, each only when
# its memory fits under the budget beside every flows pod that exists now
# (running or waiting in the gate), so no proof pod sits in the gate holding
# its request. Gives up after LAUNCH_HOURS.
launch() {
	[ -s "$PLAN" ] || die "no plan at $PLAN; run start"
	local cj proof build image prior end used pending name pick mode mem cpu after st
	cj=$(cronjob)
	proof=$(sed -n 's/^proof //p' "$PLAN")
	build=$(sed -n 's/^build //p' "$PLAN")
	image=$(sed -n 's/^image //p' "$PLAN")
	prior=$(sed -n 's/^prior //p' "$PLAN")
	end=$(($(date -u +%s) + LAUNCH_HOURS * 3600))
	while :; do
		pending=0
		used=$(budget_used)
		while read -r _ name pick mode mem cpu after; do
			k -n "$NS" get job "$name" >/dev/null 2>&1 && continue
			# A resumed run starts only once its prior run has kept its trace.
			if [ "$after" != - ]; then
				st=$(jobstate "$after")
				[ "$st" != failed ] || die "Job $after failed; $name is not started"
				[ "$st" = succeeded ] || { pending=$((pending + 1)); continue; }
			fi
			if [ $((used + mem)) -le "$BUDGET_GIB" ]; then
				jobspec "$name" "$proof" "$build" "$pick" "$mode" "$mem" "$cpu" "$image" "${prior:--}" <<<"$cj" | k create -f - >/dev/null # rule-exempt: INF-777 resume proof dry run, writes nothing to the database
				used=$((used + mem))
				echo "$(date -u +%FT%TZ) created Job $name (pick $pick $mode, ${mem}Gi); flows budget now ${used} of ${BUDGET_GIB} GiB"
			else
				pending=$((pending + 1))
			fi
		done < <(grep '^run ' "$PLAN")
		if [ "$pending" = 0 ]; then
			echo "all dry runs created; proof directory $proof"
			echo "next: $0 compare once every Job named in $PLAN has completed"
			return 0
		fi
		[ "$(date -u +%s)" -lt "$end" ] || die "$pending dry runs still wait for memory budget after $LAUNCH_HOURS hours"
		sleep 60
	done
}

# compare: one pod reads the six results. It holds COMPARE_MEM (4Gi) and does
# not wait in the memory gate, which only orders the daily shards and dry
# runs; it keeps the daily job's budget label, so the gate counts it. The
# compare tool comes from the CronJob's image, the dry runs' own build.
compare() {
	proofdir
	local image name
	image=${IMAGE:-$(cronjob | jq -r '.spec.jobTemplate.spec.template.spec.containers[0].image')}
	name=inf777-proof-compare-$(date -u +%H%M%S)
	cronjob | jq --arg name "$name" --arg py "$PY_IMAGE" --arg image "$image" --arg mem "${COMPARE_MEM:-4Gi}" \
		--arg day "${CMP_DAY:-$DAY}" --arg proof "$PROOF" --arg script "$COMPARE_PY" --arg picks "${PICKS:-1 2 3}" --arg answers "$ANSWERS" '
	  .spec.jobTemplate.spec.template as $t |
	  ($t.spec.containers[0]) as $c |
	  {apiVersion: "v1", kind: "Pod",
	   metadata: {name: $name, namespace: "apps",
	     labels: ($t.metadata.labels + {"cosmos-tax.bryanlabs.net/job": "flows-proof", "cosmos-tax.bryanlabs.net/ticket": "INF-777"})},
	   spec: ($t.spec | .restartPolicy = "Never" |
	     .volumes = ([.volumes[] | select(.name == "flows")] + [{name: "tools", emptyDir: {sizeLimit: "256Mi"}}]) |
	     .initContainers = [{name: "tools", image: $image, command: ["/bin/sh", "-c", "cp /usr/local/bin/taxflowcompare /tools/"],
	       securityContext: $c.securityContext, resources: {requests: {cpu: "100m", memory: "64Mi"}, limits: {cpu: "1", memory: "64Mi"}},
	       volumeMounts: [{name: "tools", mountPath: "/tools"}]}] |
	     .containers = [($c | .name = "proof" | .image = $py |
	       .command = ["/bin/sh", "-c", "exec python3 -I -c \"$COMPARE_PY\""] | .args = [] |
	       .env = [{name: "DAY", value: $day}, {name: "PROOF", value: $proof}, {name: "COMPARE_PY", value: $script}, {name: "PICKS", value: $picks}, {name: "ANSWERS", value: $answers}] |
	       .resources = {requests: {cpu: "100m", memory: $mem}, limits: {cpu: "2", memory: $mem}} |
	       .volumeMounts = ([.volumeMounts[] | select(.name == "flows") | .readOnly = true] + [{name: "tools", mountPath: "/tools", readOnly: true}]))])}' |
		k create -f - >/dev/null # rule-exempt: INF-777 resume proof compare pod, deleted below when it succeeds
	local phase=""
	for _ in $(seq 1 "${RUNPOD_POLLS:-8640}"); do
		phase=$(k -n "$NS" get pod "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)
		case $phase in Succeeded|Failed) break ;; esac
		sleep 5
	done
	k -n "$NS" logs "$name" -c proof 2>&1 | mask
	[ "$phase" = Succeeded ] || die "pod $name ended ${phase:-unknown}; kept for its log"
	k -n "$NS" delete pod "$name" --wait=false >/dev/null
}

# ladder [a|b|m|c|d]: the resume proof with priors it makes itself, so it needs
# no daily run. The first call picks every validator and lays out the proof
# directory; each rung then runs, per pick, a dry run as of PRIOR (AS_OF - 1)
# that keeps its trace, and beside it the full dry run to AS_OF; once the
# prior has kept its trace, the resumed dry run to AS_OF; then compare. Rung
# a is SMALL small picks, b the fee pick and two medium ones, m two
# larger medium ones, c and d the two large ones, the quicker one first. Run
# the rungs in order and stop at the first that fails.
LADDER=${XDG_CACHE_HOME:-$HOME/.cache}/inf777-ladder-plan
[ -z "$ANSWERS" ] || LADDER=${XDG_CACHE_HOME:-$HOME/.cache}/inf799-answers-plan
ladder() {
	local rung=${1:-a} cj image build out prior stamp name n r role shard mem cpu picks="" jobs="" j st
	PLAN=$LADDER
	cj=$(cronjob)
	image=${IMAGE:-$(jq -r '.spec.jobTemplate.spec.template.spec.containers[0].image' <<<"$cj")}
	build=${image##*@}
	[[ $build =~ ^sha256:[0-9a-f]{64}$ ]] || die "image $image has no digest"
	if [ ! -s "$LADDER.picks" ]; then
		[ "$(date -u +%s)" -ge "$(($(date -u -d "$AS_OF" +%s) + 3600))" ] || die "the index has not passed $AS_OF by an hour yet"
		stamp=$(date -u +%Y%m%d%H%M%S)
		local vols='[{"name":"repair","persistentVolumeClaim":{"claimName":"cosmos-tax-sdk-repair-backup"}}]'
		local mounts='[{"name":"repair","mountPath":"/repair","readOnly":true}]'
		out=$(POD_MEM=${SELECT_MEM:-8Gi} runpod "inf777-ladder-select-$stamp" "$image" \
			"STAMP=$stamp SHARDS=$SHARDS FEE_FIX=$FEE_FIX SEL_DAY=$SEL_DAY SMALL=$SMALL ANSWERS=$ANSWERS; $LADDER_SH" "$vols" "$mounts")
		echo "$out"
		PROOF=$(sed -n 's/^proof_dir //p' <<<"$out")
		[ -n "$PROOF" ] || die "select printed no proof directory"
		{
			echo "proof $PROOF"
			echo "build $build"
			echo "image $image"
			echo "asof $AS_OF"
			echo "prior $(date -u -d "$AS_OF -1 day" +%F)"
			echo "stamp ${stamp:4:8}"
		} > "$LADDER"
		grep '^pick ' <<<"$out" > "$LADDER.picks"
	fi
	PROOF=$(sed -n 's/^proof //p' "$LADDER")
	prior=$(sed -n 's/^prior //p' "$LADDER")
	[ "$(sed -n 's/^asof //p' "$LADDER")" = "$AS_OF" ] || die "the ladder was laid out for another AS_OF"
	[ "$(sed -n 's/^image //p' "$LADDER")" = "$image" ] || die "the ladder runs $(sed -n 's/^image //p' "$LADDER"), not $image"
	stamp=$(sed -n 's/^stamp //p' "$LADDER")
	name=cosmos-tax-sdk-flows-ladder-$stamp
	[ -z "$ANSWERS" ] || name=cosmos-tax-sdk-flows-answers-$stamp
	grep -v '^run ' "$LADDER" > "$LADDER.tmp"
	while read -r _ n r role shard _; do
		[ "${r#rung=}" = "$rung" ] || continue
		shard=${shard#shard=}
		# LADDER_MEM_GI runs a rung's small dry runs under a smaller limit
		# than their shard's, so they fit beside the daily shards.
		mem=${LADDER_MEM_GI:-$(shardcap "$shard")}
		cpu=2
		[ "$role" != large ] || cpu=4
		echo "run $name-${n}p $n prior $mem $cpu -"
		# A full run made beside the incremental one reads the same index.
		[ -n "$ANSWERS" ] && echo "run $name-${n}f $n full $mem $cpu $name-${n}p" ||
			echo "run $name-${n}f $n full $mem $cpu -"
		echo "run $name-${n}r $n resume $mem $cpu $name-${n}p"
		picks="$picks $n"
		jobs="$jobs $name-${n}p $name-${n}f $name-${n}r"
	done < "$LADDER.picks" >> "$LADDER.tmp"
	[ -n "$picks" ] || die "no picks on rung $rung"
	mv "$LADDER.tmp" "$LADDER"
	echo "$(date -u +%FT%TZ) rung $rung: picks$picks on $build"
	launch
	for j in $jobs; do
		while st=$(jobstate "$j") && [ "$st" = running ]; do sleep 60; done
		[ "$st" = succeeded ] || die "rung $rung: Job $j failed; kept for its log"
		echo "$(date -u +%FT%TZ) $j succeeded"
	done
	IMAGE=$image CMP_DAY=$prior PICKS=${picks# } compare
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
launch) launch ;;
compare) compare ;;
ladder) ladder "${2:-a}" ;;
testdb) testdb ;;
*) sed -n '2,40p' "$0"; exit 2 ;;
esac
