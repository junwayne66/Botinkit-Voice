"""Offline file and target checks. No serial connection or hardware identification."""
import hashlib
import json
from pathlib import Path
import sys

AFE_INPUTS = {
    'espressif__esp-sr': ('2.4.7', 'e55e16662be9ccc4ded74adca9c40344d54065216b54f228287b81ff3d7af447'),
    'espressif__esp-dsp': ('1.8.0', '1ea306b6788e638222a01e2dffb78b07e2c4ee5392bbe8a694037ac61200b355'),
    'espressif__dl_fft': ('0.8.0', '77d2869655a21c9ea423eacc34736c8498b26c24fd80e904d4f7a0b12e4ac374')
}


def verify_afe_inputs(directory):
    for name, (version, expected) in AFE_INPUTS.items():
        base = directory / name
        checks = base / 'CHECKSUMS.json'
        if not checks.is_file() or hashlib.sha256(checks.read_bytes()).hexdigest() != expected:
            sys.exit(f'Need original {name} {version} registry files')
        for row in json.loads(checks.read_text())['files']:
            path = base / row['path']
            # Model data, examples and other chips are not required for an S3-only cache.
            if name == 'espressif__esp-sr' and '/' in row['path'] and not row['path'].startswith(
                    ('src/', 'include/esp32s3/', 'lib/esp32s3/', 'esp-tts/esp_tts_chinese/esp32s3/',
                     'esp-tts/esp_tts_chinese/include/')):
                continue
            if row['path'].startswith(('examples/', 'test_apps/', 'test/', 'docs/', '.github/')):
                continue
            if not path.is_file() or hashlib.sha256(path.read_bytes()).hexdigest() != row['hash']:
                sys.exit(f"Missing or modified {name}/{row['path']}")


def verify(root):
    expected = {}
    for line in (root / 'SHA256SUMS').read_text().splitlines():
        sha, name = line.split('  ', 1)
        if name in expected:
            sys.exit('Duplicate manifest path: ' + name)
        expected[name] = sha
    files = set()
    for p in root.rglob('*'):
        name = p.relative_to(root).as_posix()
        if name.startswith(('sdk/.build/', 'sdk/.build-afe/')):
            continue
        if p.is_symlink() or p.suffix in ('.bin', '.elf', '.uf2', '.hex'):
            sys.exit('Not a board-neutral SDK: ' + name)
        if p.is_file() and name != 'SHA256SUMS' and name != '.DS_Store':
            files.add(name)
    required = {'manifest.json', 'libvfs_voice.a', 'sdk/build.sh', 'include/vfs_device.hpp',
                'sdk/components/vfs_voice/session.cpp', 'sdk/components/vfs_voice/device.cpp'}
    if files != set(expected) or not required <= files:
        sys.exit('Unexpected SDK file set: ' + str(sorted((files ^ set(expected)) | (required - files))))
    for name, sha in expected.items():
        if hashlib.sha256((root / name).read_bytes()).hexdigest() != sha:
            sys.exit('Checksum mismatch: ' + name)
    meta = json.loads((root / 'manifest.json').read_text())
    obs, build = meta['observed'], meta['build']
    if (meta['kind'] != 'component-sdk' or meta['flashable'] is not False or meta['images'] != []
            or any(meta[k] is not None for k in ('board', 'display', 'touch', 'codec', 'pmu'))
            or build['target'] != 'esp32s3' or obs['target'] != 'esp32s3'
            or obs['flash_bytes'] != 16 * 1024**2 or obs['psram_bytes'] != 8 * 1024**2
            or build['flash_size'] != '16MB' or build['psram_mode'] != 'OCT'
            or build['psram_initialization_verified'] is not False):
        sys.exit('Unexpected target or flash artifact')
    afe = meta['afe']
    if (afe['default'] is not False or afe['reference_verified'] is not False
            or afe['included_library'] != ('libvfs_afe.a' in files) or afe['model_partition']
            or afe['dependencies'] != {k: v[0] for k, v in AFE_INPUTS.items()}):
        sys.exit('Unexpected AFE profile')
    print(f'OK: {len(files)} files. ESP32-S3 16 MB / 8 MB SDK. No firmware or flash offsets.')


if __name__ == '__main__':
    if sys.argv[1:2] == ['--afe-inputs']:
        verify_afe_inputs(Path(sys.argv[2]))
    else:
        verify(Path(sys.argv[1]) if len(sys.argv) > 1 else Path(__file__).resolve().parent)
