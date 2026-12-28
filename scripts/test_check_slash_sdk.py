from contextlib import nullcontext
import importlib.util
import io
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
import tempfile
import unittest
from unittest.mock import patch


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


check = load('check_slash_sdk')
cache = load('slash_sdk_cache')


def test_directory():
    return check.owned_tempdir(parent=os.environ.get('GOTMPDIR', '/tmp'))


class HarnessTests(unittest.TestCase):
    def test_disappearing_file_is_ignored(self):
        with test_directory() as temp:
            with patch.object(check.os, 'walk', return_value=[(temp, [], ['already-removed'])]):
                self.assertEqual(check.tree_bytes(temp), 0)

    def test_poll_exception_kills_and_reaps_process(self):
        children = []
        popen = check.subprocess.Popen

        def launch(*args, **kwargs):
            child = popen(*args, **kwargs)
            children.append(child)
            return child

        with test_directory() as temp:
            with patch.object(check.subprocess, 'Popen', side_effect=launch), patch.object(check, 'tree_bytes', side_effect=OSError):
                with self.assertRaises(OSError):
                    check.run([sys.executable, '-c', 'import time; time.sleep(60)'], os.environ.copy(), temp)
        self.assertEqual(len(children), 1)
        self.assertIsNotNone(children[0].poll())

    def test_resolved_sdk_requires_exact_version_source_and_no_replace(self):
        module = {'Path': 'github.com/cosmos/cosmos-sdk', 'Version': 'v0.47.7',
                  'Dir': str(check.SDK)}
        self.assertTrue(check.resolved_sdk_matches(json.dumps(module)))
        for mismatch in ({'Version': 'v0.47.8'}, {'Dir': '/tmp/other-sdk'},
                         {'Path': 'other/module'}, {'Replace': {'Dir': str(check.SDK)}}):
            with self.subTest(mismatch=mismatch):
                self.assertFalse(check.resolved_sdk_matches(json.dumps(module | mismatch)))
        for malformed in (b'not json', b'{}', b'null', b'[]'):
            self.assertFalse(check.resolved_sdk_matches(malformed))

    def test_module_preflight_refuses_before_copy_or_tests(self):
        with test_directory() as temp, patch.object(check, 'owned_tempdir', return_value=nullcontext(temp)), patch.object(check, 'run', return_value={'passed': False}) as run, patch.object(check.shutil, 'copytree') as copy:
            with self.assertRaisesRegex(ValueError, 'resolved_sdk_mismatch'):
                check.main()
        self.assertEqual(run.call_count, 1)
        self.assertEqual(run.call_args.args[0], ['go', 'list', '-m', '-json', 'github.com/cosmos/cosmos-sdk'])
        copy.assert_not_called()

    def test_signal_handlers_are_restored(self):
        previous = {sig: signal.getsignal(sig) for sig in check.TERMINATION_SIGNALS}
        with self.assertRaises(check.Termination):
            with check.termination_cleanup():
                os.kill(os.getpid(), signal.SIGTERM)
        self.assertEqual(previous, {sig: signal.getsignal(sig) for sig in previous})

    def test_inherited_ignored_signal_is_preserved(self):
        previous = signal.signal(signal.SIGHUP, signal.SIG_IGN)
        try:
            with check.termination_cleanup():
                self.assertEqual(signal.getsignal(signal.SIGHUP), signal.SIG_IGN)
                os.kill(os.getpid(), signal.SIGHUP)
            self.assertEqual(signal.getsignal(signal.SIGHUP), signal.SIG_IGN)
        finally:
            signal.signal(signal.SIGHUP, previous)

    def test_first_signal_during_directory_cleanup_removes_entire_tree(self):
        original = check.tempfile.TemporaryDirectory._rmtree
        observed = []

        def interrupt_then_remove(path, *args, **kwargs):
            observed.append(path)
            os.kill(os.getpid(), signal.SIGTERM)
            return original(path, *args, **kwargs)

        with self.assertRaises(check.Termination):
            with check.termination_cleanup():
                with patch.object(check.tempfile.TemporaryDirectory, '_rmtree', side_effect=interrupt_then_remove):
                    with test_directory() as temp:
                        (Path(temp) / 'sdk').mkdir()
                        (Path(temp) / 'sdk' / 'source.go').write_text('synthetic')
        self.assertEqual(len(observed), 1)
        self.assertFalse(Path(temp).exists())

    def assert_signal_cleanup(self, signum):
        # A real supervisor calls the production entrypoint, substituting only
        # its workload with a synthetic sleeper. Readiness is written by the
        # child before the signal is sent; spawning defers parent termination.
        script = '''
import importlib.util, json, os, sys, tempfile
from pathlib import Path
spec = importlib.util.spec_from_file_location('check', sys.argv[1])
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)
ready = Path(sys.argv[2])
state = Path(sys.argv[3])
owned = None
child_code = "import json, os, sys, time; from pathlib import Path; Path(sys.argv[1]).write_text(json.dumps({'pid': os.getpid(), 'temp': sys.argv[2]})); time.sleep(60)"
def execute():
    global owned
    with check.owned_tempdir(parent=os.environ.get('GOTMPDIR', '/tmp')) as temp:
        owned = temp
        check.run([sys.executable, '-c', child_code, str(ready), temp], os.environ.copy(), temp)
check.execute = execute
code = check.entrypoint()
pid = json.loads(ready.read_text())['pid']
try:
    os.waitpid(pid, os.WNOHANG)
    reaped = False
except ChildProcessError:
    reaped = True
state.write_text(json.dumps({'reaped': reaped, 'temporary_directory_removed': not Path(owned).exists()}))
sys.exit(code)
'''
        with test_directory() as temp:
            ready, state = Path(temp) / 'ready.json', Path(temp) / 'state.json'
            supervisor = subprocess.Popen([sys.executable, '-c', script, str(Path(check.__file__)), str(ready), str(state)],
                                          stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                          start_new_session=True,
                                          preexec_fn=check.partial(check.child_limits, os.getpid()))
            child = None
            try:
                deadline = time.monotonic() + 10
                while time.monotonic() < deadline:
                    if ready.exists():
                        try:
                            child = json.loads(ready.read_text())
                            break
                        except ValueError:
                            pass
                    if supervisor.poll() is not None:
                        self.fail('supervisor exited before readiness')
                    time.sleep(0.01)
                self.assertIsNotNone(child, 'synthetic child did not become ready')
                supervisor.send_signal(signum)
                output, errors = supervisor.communicate(timeout=10)
                self.assertEqual(supervisor.returncode, 128 + signum)
                self.assertEqual(errors, b'')
                self.assertEqual(json.loads(output), {'passed': False, 'interrupted_signal': signum})
                self.assertEqual(json.loads(state.read_text()),
                                 {'reaped': True, 'temporary_directory_removed': True})
                self.assertFalse(Path(child['temp']).exists())
                with self.assertRaises(ProcessLookupError):
                    os.kill(child['pid'], 0)
            finally:
                if supervisor.poll() is None:
                    os.killpg(supervisor.pid, signal.SIGKILL)
                supervisor.communicate(timeout=10)
                if child is not None:
                    try:
                        os.killpg(child['pid'], signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                    if Path(child['temp']).exists():
                        check.shutil.rmtree(child['temp'])

    def test_sigterm_kills_reaps_and_removes_temporary_directory(self):
        self.assert_signal_cleanup(signal.SIGTERM)

    def test_sighup_kills_reaps_and_removes_temporary_directory(self):
        self.assert_signal_cleanup(signal.SIGHUP)

    def test_sigint_kills_reaps_and_removes_temporary_directory(self):
        self.assert_signal_cleanup(signal.SIGINT)

    @unittest.skipUnless(sys.platform == 'linux', 'Linux parent-death containment')
    def test_killed_nested_supervisor_does_not_orphan_its_sleeper(self):
        # A disposable subreaper adopts and reaps the nested orphan, avoiding
        # dependence on the host/container init process for this assertion.
        script = '''
import ctypes, importlib.util, json, os, signal, subprocess, sys, time
from pathlib import Path
spec = importlib.util.spec_from_file_location('check', sys.argv[1])
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)
libc = ctypes.CDLL(None, use_errno=True)
assert libc.prctl(36, 1, 0, 0, 0) == 0
ready = Path(sys.argv[2])
worker = "import importlib.util, os, sys; spec=importlib.util.spec_from_file_location('check',sys.argv[1]); check=importlib.util.module_from_spec(spec); spec.loader.exec_module(check); check.run([sys.executable,'-c',\\\"import os,sys,time; from pathlib import Path; Path(sys.argv[1]).write_text(str(os.getpid())); time.sleep(60)\\\",sys.argv[2]],os.environ.copy(),sys.argv[3])"
parent = subprocess.Popen([sys.executable, '-c', worker, sys.argv[1], str(ready), sys.argv[3]],
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          preexec_fn=check.partial(check.child_limits, os.getpid()))
pid = None
reaped = False
try:
    deadline = time.monotonic() + 5
    while not ready.exists() and time.monotonic() < deadline:
        time.sleep(0.01)
    pid = int(ready.read_text())
    parent.kill()
    parent.communicate(timeout=5)
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        waited, status = os.waitpid(pid, os.WNOHANG)
        if waited:
            reaped = os.WIFSIGNALED(status) and os.WTERMSIG(status) == signal.SIGKILL
            break
        time.sleep(0.01)
    assert reaped
    print(json.dumps({'nested_child_killed_and_reaped': True}))
finally:
    if parent.poll() is None:
        parent.kill()
    parent.communicate(timeout=5)
    if pid is not None and not reaped:
        try:
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, 0)
        except (ProcessLookupError, ChildProcessError):
            pass
'''
        with test_directory() as temp:
            result = check.run([sys.executable, '-c', script, str(Path(check.__file__)),
                                str(Path(temp) / 'ready'), temp], os.environ.copy(), temp,
                               validate_output=lambda out: json.loads(out) == {'nested_child_killed_and_reaped': True})
        self.assertTrue(result['passed'])

    def test_cache_protocol_miss_and_blank_lines_are_read_only(self):
        with test_directory() as temp:
            source = Path(temp)
            request = b'{"ID":1,"Command":"get","ActionID":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}\n\n{"ID":2,"Command":"close"}\n'
            stream = io.TextIOWrapper(io.BytesIO(request))
            output = io.StringIO()
            with patch.object(cache, 'CACHE', source), patch.object(cache.sys, 'stdin', stream), patch.object(cache.sys, 'stdout', output):
                cache.main()
            responses = [json.loads(line) for line in output.getvalue().splitlines()]
            self.assertEqual(len(responses), 3)
            self.assertTrue(responses[1]['Miss'])
            self.assertEqual(list(source.iterdir()), [])


if __name__ == '__main__':
    unittest.main()
