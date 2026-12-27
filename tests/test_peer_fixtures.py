import copy
import hashlib
import http.client
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest import mock
import urllib.error

from peer_fixtures import (build_command, download_archive, extract_archive, read_peers,
                           verify_fixture)


class PeerFixtureTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.peer = copy.deepcopy(read_peers()[0])
        self.prefix = self.peer['repo'].split('/')[1] + '-' + self.peer['commit']

    def archive(self, entries):
        path = self.root / 'source.tar.gz'
        with tarfile.open(path, 'w:gz') as archive:
            for name, kind in entries:
                member = tarfile.TarInfo(name)
                member.type = kind
                if kind == tarfile.REGTYPE:
                    member.size = 6
                    archive.addfile(member, io.BytesIO(b'module'))
                else:
                    member.linkname = '../../outside'
                    archive.addfile(member)
        self.peer['archive_sha256'] = hashlib.sha256(path.read_bytes()).hexdigest()
        return path

    def test_fixed_source_extracts_the_expected_module(self):
        archive = self.archive([(self.prefix + '/go.mod', tarfile.REGTYPE)])
        source = extract_archive(archive, self.peer, self.root / 'out')
        self.assertEqual((source / 'go.mod').read_bytes(), b'module')

    def test_checksum_and_archive_escape_are_rejected(self):
        archive = self.archive([(self.prefix + '/go.mod', tarfile.REGTYPE)])
        self.peer['archive_sha256'] = '0' * 64
        with self.assertRaisesRegex(ValueError, 'checksum'):
            extract_archive(archive, self.peer, self.root / 'out')
        for name, kind in [('other-root/go.mod', tarfile.REGTYPE),
                           (self.prefix + '/../outside', tarfile.REGTYPE),
                           ('/absolute/file', tarfile.REGTYPE),
                           (self.prefix + '/link', tarfile.SYMTYPE),
                           (self.prefix + '/hardlink', tarfile.LNKTYPE)]:
            with self.subTest(name=name):
                archive = self.archive([(name, kind)])
                with self.assertRaises(ValueError):
                    extract_archive(archive, self.peer, self.root / 'out')
        self.assertFalse((self.root / 'outside').exists())

    def test_manifest_rejects_mutable_or_inconsistent_coordinates(self):
        for field, value in [('commit', 'main'), ('archive_url', 'https://example.com/source'),
                             ('archive_sha256', 'bad'), ('module_directory', '../elsewhere')]:
            with self.subTest(field=field):
                peers = read_peers()
                peers[0][field] = value
                path = self.root / 'peers.json'
                path.write_text(json.dumps({'schemaVersion': 1, 'peers': peers}))
                with self.assertRaises(ValueError):
                    read_peers(path)

    def test_nested_module_uses_the_candidate_sdk_without_peer_release_inputs(self):
        peer = next(peer for peer in read_peers() if peer['name'] == 'ffmpeg')
        command = build_command(peer, self.root / 'src', self.root / 'out',
                                {'sdk': 'candidate-sdk@sha256:test'}, 'linux/arm64', 'fixture.so')
        self.assertIn('RULEGO_PLUGIN_SOURCE=/workspace/plugin', command)
        self.assertIn('linux/arm64', command)
        self.assertEqual(command[-3:], ['candidate-sdk@sha256:test', '.', '/output/fixture.so'])

    def test_download_retries_transient_responses_and_verifies_received_bytes(self):
        body = b'archive bytes'
        self.peer['archive_sha256'] = hashlib.sha256(body).hexdigest()
        failures = [urllib.error.HTTPError(self.peer['archive_url'], code, '', {}, None)
                    for code in (429, 503)]
        failures.append(http.client.IncompleteRead(b"partial", 42))
        with mock.patch('peer_fixtures.urllib.request.urlopen',
                        side_effect=[*failures, io.BytesIO(body)]) as download, \
                mock.patch('peer_fixtures.time.sleep'):
            download_archive(self.peer, self.root / 'source.tar.gz')
        self.assertEqual(download.call_count, 4)
        self.assertEqual((self.root / 'source.tar.gz').read_bytes(), body)
        with mock.patch('peer_fixtures.urllib.request.urlopen', return_value=io.BytesIO(b'wrong')):
            with self.assertRaisesRegex(ValueError, 'checksum'):
                download_archive(self.peer, self.root / 'bad.tar.gz')
        self.assertFalse((self.root / 'bad.tar.gz').exists())

    def test_verification_checks_checksum_file_as_well_as_binary_sidecar(self):
        plugin = self.root / 'fixture.so'
        plugin.write_bytes(b'fixture bytes')
        digest = hashlib.sha256(plugin.read_bytes()).hexdigest()
        release = {'abi_id': 'abi-' + 'a' * 64, 'lock_digest': 'sha256:' + 'b' * 64,
                   'runtime': 'legacy'}
        sidecar = {'abi_id': release['abi_id'], 'lock_digest': release['lock_digest'],
                   'platform': 'linux/amd64', 'plugin_sha256': digest}
        Path(str(plugin) + '.abi.json').write_text(json.dumps(sidecar))
        checksum_path = Path(str(plugin) + '.sha256')
        checksum_path.write_text(digest + '  fixture.so' + chr(10))
        verify_fixture(plugin, release, 'linux/amd64')
        for checksum in ['0' * 64 + '  fixture.so', digest + '  other.so']:
            checksum_path.write_text(checksum)
            with self.assertRaisesRegex(ValueError, 'checksum file'):
                verify_fixture(plugin, release, 'linux/amd64')
        checksum_path.write_text(digest + '  fixture.so')
        with self.assertRaisesRegex(ValueError, 'platform'):
            verify_fixture(plugin, release, 'linux/arm64')


if __name__ == '__main__':
    unittest.main()
