#!/usr/bin/env python3
"""Verify deliberately selected RuleGo source with an isolated temporary modfile."""

import argparse
import json
from pathlib import Path
import re
import shutil
import subprocess

ROOT = Path(__file__).resolve().parents[1]
CORE_MODULE = 'github.com/rulego/rulego'
PLUGIN_MODULE = 'github.com/killbus/rulego-indexed-media'


def require(condition, message):
    if not condition:
        raise ValueError(message)


def output(command):
    return subprocess.check_output(command, cwd=ROOT, text=True).strip()


def verify_module(module, source_root):
    require(module['Path'] == CORE_MODULE, 'selected core module Path mismatch')
    require(Path(module['Dir']).resolve() == source_root,
            'selected core module Dir mismatch')
    require(Path(module['Replace']['Dir']).resolve() == source_root,
            'selected core module Replace.Dir mismatch')
    require(Path(module['GoMod']).resolve() == source_root / 'go.mod',
            'selected core module GoMod mismatch')


def prepare(source_root, expected_commit, modfile, summary_file=None):
    require(re.fullmatch(r'[0-9a-f]{40}', expected_commit) is not None,
            'expected source commit must be an immutable SHA')
    require(modfile.suffix == '.mod', 'temporary modfile must end in .mod')
    require(not modfile.is_relative_to(ROOT) and
            not modfile.is_relative_to(source_root),
            'temporary modfile must be outside both source checkouts')
    require(output(['git', '-C', str(source_root), 'rev-parse', 'HEAD']) ==
            expected_commit, 'source HEAD differs from expected commit')
    require(output(['go', '-C', str(source_root), 'list', '-m']) == CORE_MODULE,
            'source root module identity mismatch')
    shutil.copyfile(ROOT / 'go.mod', modfile)
    shutil.copyfile(ROOT / 'go.sum', modfile.with_suffix('.sum'))
    subprocess.run(['go', 'mod', 'edit', f'-modfile={modfile}',
                    f'-replace={CORE_MODULE}={source_root}'], cwd=ROOT, check=True)
    selected = ['go', 'list', '-mod=mod', f'-modfile={modfile}']
    require(output(selected + ['-m']) == PLUGIN_MODULE,
            'indexed main module identity mismatch')
    module = json.loads(output(selected + ['-m', '-json', CORE_MODULE]))
    verify_module(module, source_root)
    print(json.dumps(module, indent=2))
    subprocess.run(selected + ['-f', '{{.ImportPath}} {{.Dir}}',
                               CORE_MODULE + '/components/flow',
                               CORE_MODULE + '/utils/cache'], cwd=ROOT, check=True)
    if summary_file is not None:
        with summary_file.open('a', encoding='utf-8') as stream:
            stream.write(
                f'Source-only integration against killbus/rulego@{expected_commit}.\n'
                'Uses an isolated temporary modfile; does not prove canonical '
                'module availability, Plugin ABI, SDK/runtime compatibility or '
                'release readiness.\n')


def verify_unchanged(source_root):
    subprocess.run(['git', 'diff', '--exit-code', '--', 'go.mod', 'go.sum'],
                   cwd=ROOT, check=True)
    subprocess.run(['git', '-C', str(source_root), 'diff', '--exit-code', '--',
                    'go.mod', 'go.sum'], cwd=ROOT, check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    prepare_parser = commands.add_parser('prepare')
    prepare_parser.add_argument('--source-root', type=Path, required=True)
    prepare_parser.add_argument('--expected-commit', required=True)
    prepare_parser.add_argument('--modfile', type=Path, required=True)
    prepare_parser.add_argument('--summary-file', type=Path)
    unchanged_parser = commands.add_parser('unchanged')
    unchanged_parser.add_argument('--source-root', type=Path, required=True)
    args = parser.parse_args()
    source_root = args.source_root.resolve()
    if args.command == 'prepare':
        prepare(source_root, args.expected_commit, args.modfile.resolve(),
                args.summary_file)
    else:
        verify_unchanged(source_root)


if __name__ == '__main__':
    main()
