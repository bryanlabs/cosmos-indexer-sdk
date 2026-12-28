#!/usr/bin/env python3
"""Read-only Go cache protocol adapter. Never writes to the shared build cache.
Go supports a get-only cache: cache misses build in GOTMPDIR without retention.
All protocol errors become misses; no file contents or diagnostics are printed.
"""
import base64
import json
from pathlib import Path
import sys

CACHE = Path('/Users/danb/.cache/go-build')


def send(data):
    print(json.dumps(data), flush=True)


def main():
    send({'ID': 0, 'KnownCommands': ['get', 'close']})
    for line in sys.stdin.buffer:
        if not line.strip():
            continue
        req = json.loads(line)
        if req['Command'] == 'close':
            send({'ID': req['ID']})
            return
        response = {'ID': req['ID'], 'Miss': True}
        try:
            action = base64.b64decode(req['ActionID'], validate=True).hex()
            if len(action) != 64:
                raise ValueError('id')
            with (CACHE / action[:2] / (action + '-a')).open('rb') as stream:
                header = stream.read(176)
            parts = header.split()
            if len(header) != 175 or len(parts) != 5 or parts[0] != b'v1' or parts[1].decode() != action:
                raise ValueError('header')
            output = bytes.fromhex(parts[2].decode())
            if len(output) != 32:
                raise ValueError('output')
            size = int(parts[3])
            path = CACHE / output.hex()[:2] / (output.hex() + '-d')
            if size < 0 or path.stat().st_size != size:
                raise ValueError('size')
            response = {'ID': req['ID'], 'OutputID': base64.b64encode(output).decode(),
                        'Size': size, 'DiskPath': str(path)}
        except (OSError, ValueError, KeyError):
            pass
        send(response)


if __name__ == '__main__':
    try:
        main()
    except Exception as error:
        # Do not relay a traceback or cache payload, even for protocol failure.
        print(json.dumps({'protocol_failures': 1, 'failure_type_counts': [int(isinstance(error, kind)) for kind in (KeyError, TypeError, ValueError, OSError)]}), file=sys.stderr)
        raise SystemExit(1)
