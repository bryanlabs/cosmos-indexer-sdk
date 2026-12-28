#!/usr/bin/env python3
"""Offline, synthetic SDK keeper regression and local-source candidate.
Only aggregate counts are emitted, including on compiler errors. No DB/node calls.
Temporary compiler work is bounded on /tmp, not the worker thin pool.
"""
from contextlib import contextmanager
import ctypes
from functools import partial
import hashlib
import json
import os
from pathlib import Path
import resource
import re
import signal
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
SDK = Path('/Users/danb/go/pkg/mod/github.com/cosmos/cosmos-sdk@v0.47.7')
SOURCE = SDK / 'x/distribution/keeper/grpc_query.go'
PIN = '739f36cb9aebde09aa22e324b92aada567895de0c11d30ae6fa9564ab2c0232f'
OLD = '''		if result.ValidatorPeriod < req.StartingHeight || result.ValidatorPeriod > req.EndingHeight {
			return nil, nil
		}'''
NEW = '''		// The prefix store strips the validator prefix, leaving height || period.
		if len(key) != 16 || result.ValidatorPeriod != binary.BigEndian.Uint64(key[8:]) {
			return nil, status.Error(codes.Internal, "invalid slash event key")
		}
		height := binary.BigEndian.Uint64(key[:8])
		if height < req.StartingHeight || height > req.EndingHeight {
			return nil, nil
		}'''


TERMINATION_SIGNALS = (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)


class Termination(BaseException):
    def __init__(self, signum):
        self.signum = signum


@contextmanager
def termination_cleanup():
    def interrupt(signum, _frame):
        # Repeated termination must not interrupt process reaping or rmtree.
        for sig in TERMINATION_SIGNALS:
            signal.signal(sig, signal.SIG_IGN)
        raise Termination(signum)

    previous = {sig: signal.getsignal(sig) for sig in TERMINATION_SIGNALS}
    try:
        for sig in TERMINATION_SIGNALS:
            if previous[sig] != signal.SIG_IGN:
                signal.signal(sig, interrupt)
        yield
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)


@contextmanager
def owned_tempdir(parent='/tmp'):
    temp = tempfile.TemporaryDirectory(prefix='slash-sdk-', dir=parent)
    try:
        yield temp.name
    finally:
        # A first signal during normal rmtree must not detach the finalizer and
        # leave a partial tree. Deliver pending termination only after cleanup.
        previous_mask = signal.pthread_sigmask(signal.SIG_BLOCK, TERMINATION_SIGNALS)
        try:
            temp.cleanup()
        finally:
            signal.pthread_sigmask(signal.SIG_SETMASK, previous_mask)


def child_limits(parent_pid):
    if sys.platform == 'linux':
        # Nested test supervisors use separate sessions. Kill each child if its
        # immediate parent dies, including when an outer process group is killed.
        libc = ctypes.CDLL(None, use_errno=True)
        if libc.prctl(1, signal.SIGKILL, 0, 0, 0) != 0:
            raise OSError(ctypes.get_errno(), 'parent_death_signal')
        if os.getppid() != parent_pid:
            os.kill(os.getpid(), signal.SIGKILL)
    signal.pthread_sigmask(signal.SIG_UNBLOCK, TERMINATION_SIGNALS)
    resource.setrlimit(resource.RLIMIT_FSIZE, (128 * 1024**2, 128 * 1024**2))
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))


def tree_bytes(root):
    total = 0
    for directory, _, files in os.walk(root):
        for filename in files:
            try:
                total += (Path(directory) / filename).stat().st_size
            except FileNotFoundError:
                pass
    return total


def run(args, env, temp, validate_output=None):
    # Never relay compiler/test payloads. Pipe capture is not a hard memory bound.
    # Inputs are public source and deterministic synthetic records only.
    p = None
    stopped = False
    try:
        # Defer termination until the child handle is owned by this finally block.
        previous_mask = signal.pthread_sigmask(signal.SIG_BLOCK, TERMINATION_SIGNALS)
        try:
            p = subprocess.Popen(args, cwd=ROOT, env=env, stdout=subprocess.PIPE,
                                 stderr=subprocess.STDOUT, start_new_session=True,
                                 preexec_fn=partial(child_limits, os.getpid()))
        finally:
            signal.pthread_sigmask(signal.SIG_SETMASK, previous_mask)
        deadline = time.monotonic() + 240
        while True:
            try:
                output, _ = p.communicate(timeout=1)
                break
            except subprocess.TimeoutExpired:
                if time.monotonic() >= deadline or tree_bytes(temp) > 512 * 1024**2:
                    os.killpg(p.pid, signal.SIGKILL)
                    output, _ = p.communicate()
                    stopped = True
                    break
    finally:
        if p is not None:
            # Also kill descendants when the group leader has already exited.
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            p.communicate()
    events = []
    for line in output.splitlines():
        try:
            event = json.loads(line)
            if isinstance(event, dict):
                events.append(event)
        except (ValueError, UnicodeError):
            pass
    python_count = re.search(rb'Ran ([0-9]+) tests?', output)
    valid = validate_output(output) if p.returncode == 0 and validate_output else True
    return {'passed': p.returncode == 0 and not stopped and valid,
            'tests_passed': sum(x.get('Action') == 'pass' and bool(x.get('Test')) for x in events) + (int(python_count[1]) if python_count and p.returncode == 0 else 0),
            'tests_failed': sum(x.get('Action') == 'fail' and bool(x.get('Test')) for x in events),
            'cache_failure_counts': [sum(x.get('failure_type_counts', [0, 0, 0, 0])[i] for x in events) for i in range(4)],
            'tests_skipped': sum(x.get('Action') == 'skip' and bool(x.get('Test')) for x in events),
            'diagnostic_bytes': len(output), 'bounded_stop': stopped}


def resolved_sdk_matches(output):
    try:
        module = json.loads(output)
        return (module['Path'] == 'github.com/cosmos/cosmos-sdk'
                and module['Version'] == 'v0.47.7'
                and 'Replace' not in module
                and Path(module['Dir']).resolve() == SDK.resolve())
    except (ValueError, KeyError, TypeError):
        return False


def main():
    with termination_cleanup():
        return execute()


def execute():
    raw = SOURCE.read_bytes()
    if hashlib.sha256(raw).hexdigest() != PIN:
        raise ValueError('pin')
    text = raw.decode()
    if text.count(OLD) != 1 or text.count('import (') != 1:
        raise ValueError('source')
    fixed = text.replace('import (', 'import (\n\t"encoding/binary"', 1).replace(OLD, NEW, 1)
    env = os.environ.copy()
    env.update(GOPROXY='off', GOSUMDB='off', GOTOOLCHAIN='local', GOWORK='off',
               GOFLAGS='-mod=readonly -p=2', PYTHONDONTWRITEBYTECODE='1')
    with owned_tempdir() as temp:
        env['GOTMPDIR'] = temp
        env['GOCACHE'] = str(Path(temp) / 'fallback-cache')
        env['GOCACHEPROG'] = sys.executable + ' ' + str(ROOT / 'scripts/slash_sdk_cache.py')
        preflight = run(['go', 'list', '-m', '-json', 'github.com/cosmos/cosmos-sdk'],
                        env, temp, validate_output=resolved_sdk_matches)
        if not preflight['passed']:
            raise ValueError('resolved_sdk_mismatch')
        # Go 1.27 deliberately refuses -overlay within GOMODCACHE. Use a
        # bounded local module copy on the OS disk instead, leaving the cache
        # immutable. Refuse before copying if the SDK grows beyond this bound.
        if sum(x.stat().st_size for x in SDK.rglob('*') if x.is_file()) > 100 * 1024**2:
            raise ValueError('sdk_copy_bound')
        local_sdk = Path(temp) / 'sdk'
        shutil.copytree(SDK, local_sdk)
        replacement = local_sdk / SOURCE.relative_to(SDK)
        replacement.chmod(0o600)
        replacement.write_text(fixed)
        modfile = Path(temp) / 'go.mod'
        modfile.write_text((ROOT / 'go.mod').read_text() + '\nreplace github.com/cosmos/cosmos-sdk => ' + str(local_sdk) + '\n')
        shutil.copyfile(ROOT / 'go.sum', Path(temp) / 'go.sum')
        base = ['go', 'test', '-json', '-count=1', '-timeout=90s']
        results = {
            'harness': run([sys.executable, '-m', 'unittest', 'discover', '-s', 'scripts', '-p', 'test_check_slash_sdk.py'], env, temp),
            'cached_sdk': run(base + ['./internal/slashsdk'], env, temp),
            'fail_closed': run(base + ['./tools/retailproof'], env, temp),
            'candidate': run(base + ['-modfile=' + str(modfile), './internal/slashsdk', '-args', '-sdk-height-candidate'], env, temp),
        }
    print(json.dumps({'passed': all(x['passed'] for x in results.values()),
                      'runs': results, 'runs_count': len(results),
                      'module_preflight': preflight,
                      'live_requests': None, 'database_requests': None,
                      'request_measurement': 'not_instrumented'}, sort_keys=True))
    return 0 if all(x['passed'] for x in results.values()) else 1


def entrypoint():
    try:
        return main()
    except Termination as exc:
        print(json.dumps({'passed': False, 'interrupted_signal': exc.signum}))
        return 128 + exc.signum
    except Exception:
        print(json.dumps({'passed': False, 'sanitized_errors': 1}))
        return 1


if __name__ == '__main__':
    raise SystemExit(entrypoint())
