#!/usr/bin/env python3
"""Build immutable functional peer fixtures using the indexed candidate's SDK."""

import argparse
import hashlib
import http.client
import json
from pathlib import Path, PurePosixPath
import re
import subprocess
import tarfile
import tempfile
import time
import urllib.error
import urllib.request

from plugin_contract import ROOT, read_release, require, verify_sidecar


def read_peers(path=ROOT / 'tests/e2e/peers.json'):
    manifest = json.loads(path.read_text(encoding='utf-8'))
    require(manifest.get('schemaVersion') == 1, 'unknown peer fixture schema')
    peers = manifest['peers']
    require(isinstance(peers, list) and len(peers) == 2, 'expected two functional peers')
    require({peer['name'] for peer in peers} == {'origin', 'ffmpeg'}, 'invalid peer names')
    for peer in peers:
        require(re.fullmatch(r'killbus/rulego-[a-z-]+', peer['repo']) is not None,
                'invalid peer repository')
        require(re.fullmatch(r'[0-9a-f]{40}', peer['commit']) is not None,
                'peer source must use an immutable commit')
        require(re.fullmatch(r'[0-9a-f]{64}', peer['archive_sha256']) is not None,
                'invalid peer archive checksum')
        require(peer['archive_url'] ==
                f"https://codeload.github.com/{peer['repo']}/tar.gz/{peer['commit']}",
                'archive URL must identify the pinned repository and commit')
        module = PurePosixPath(peer['module_directory'])
        require(not module.is_absolute() and '..' not in module.parts and
                str(module) == peer['module_directory'] and '\\' not in str(module),
                'invalid fixture module directory')
    return peers


def download_archive(peer, destination):
    for attempt in range(4):
        try:
            with urllib.request.urlopen(peer['archive_url'], timeout=60) as response:
                data = response.read()
            break
        except (urllib.error.URLError, TimeoutError, ConnectionError, http.client.HTTPException) as error:
            if isinstance(error, urllib.error.HTTPError) and error.code != 429 and error.code < 500:
                raise
            if attempt == 3:
                raise
            time.sleep(2 ** (attempt + 1))
    require(hashlib.sha256(data).hexdigest() == peer['archive_sha256'],
            f"archive checksum mismatch: {peer['name']}")
    destination.write_bytes(data)


def extract_archive(archive_path, peer, directory):
    require(hashlib.sha256(archive_path.read_bytes()).hexdigest() == peer['archive_sha256'],
            'archive checksum mismatch before extraction')
    prefix = peer['repo'].split('/')[1] + '-' + peer['commit']
    with tarfile.open(archive_path, 'r:gz') as archive:
        members = archive.getmembers()
        require(bool(members), 'empty peer archive')
        for member in members:
            path = PurePosixPath(member.name)
            require(not path.is_absolute() and '..' not in path.parts and
                    path.parts[0] == prefix and '\\' not in member.name,
                    'archive path escapes pinned source root')
            # The pinned GitHub archives contain only regular files/directories.
            # Reject links and devices instead of following them into the workspace.
            require(member.isfile() or member.isdir(), 'unsupported archive entry')
        archive.extractall(directory, members=members, filter='data')
    source = directory / prefix
    require((source / peer['module_directory'] / 'go.mod').is_file(),
            'fixture module go.mod missing')
    return source


def verify_fixture(plugin, release, platform):
    sidecar = verify_sidecar(plugin, release, platform)
    checksum = Path(str(plugin) + '.sha256').read_text(encoding='utf-8').split()
    require(checksum == [sidecar['plugin_sha256'], plugin.name],
            'fixture checksum file mismatch')
    return sidecar


def build_command(peer, source, output, release, platform, artifact):
    module = peer['module_directory']
    source_path = '/workspace' if module == '.' else '/workspace/' + module
    return ['docker', 'run', '--rm', '--platform', platform,
            '-e', 'RULEGO_PLUGIN_SOURCE=' + source_path,
            '-v', f'{source}:/workspace:ro', '-v', f'{output}:/output',
            release['sdk'], '.', '/output/' + artifact]


def build_peers(peers, release, output, platform):
    output.mkdir(parents=True, exist_ok=True)
    output.chmod(0o777)
    # Pull/build are performed on the native CI runner, never a local ABI proxy.
    for attempt in range(4):
        result = subprocess.run(['docker', 'pull', '--platform', platform, release['sdk']])
        if result.returncode == 0:
            break
        if attempt == 3:
            result.check_returncode()
        time.sleep(2 ** (attempt + 1))
    receipt = {'purpose': 'functional source fixtures; not shipping-family proof',
               'sdk': release['sdk'], 'abi_id': release['abi_id'],
               'platform': platform, 'peers': []}
    paths = {}
    with tempfile.TemporaryDirectory(prefix='peer-sources-', dir=output) as temporary:
        directory = Path(temporary)
        for peer in peers:
            archive = directory / (peer['name'] + '.tar.gz')
            download_archive(peer, archive)
            source = extract_archive(archive, peer, directory)
            artifact = peer['name'] + '-fixture-' + platform.replace('/', '-') + '.so'
            subprocess.run(build_command(peer, source, output, release, platform, artifact),
                           check=True)
            plugin = output / artifact
            sidecar = verify_fixture(plugin, release, platform)
            receipt['peers'].append({**peer, 'artifact': artifact, 'sidecar': sidecar})
            paths[peer['name'].upper() + '_PLUGIN'] = str(plugin)
    (output / 'provenance.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    return paths


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--check', action='store_true', help='validate pins without building')
    parser.add_argument('--platform', choices=('linux/amd64', 'linux/arm64'))
    parser.add_argument('--output', type=Path, default=ROOT / 'tmp/peer-fixtures')
    parser.add_argument('--github-env', type=Path)
    args = parser.parse_args()
    peers = read_peers()
    if args.check:
        return
    require(args.platform is not None and args.github_env is not None,
            'building requires --platform and --github-env')
    paths = build_peers(peers, read_release(), args.output.resolve(), args.platform)
    with args.github_env.open('a', encoding='utf-8') as stream:
        for key, value in paths.items():
            require('\n' not in value and '\r' not in value, 'invalid artifact path')
            stream.write(f'{key}={value}\n')


if __name__ == '__main__':
    main()
