"""Build the ESP32-S3 SDK from local, pinned inputs without invoking a flash target."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
from verify import AFE_INPUTS

HERE = Path(__file__).resolve().parent
SOURCE = HERE.parent
OUTPUT = SOURCE.parents[1] / 'dist' / 'esp32'
# Use the component registry's original checksums, including the original licences.
INPUTS = {
    'ESP_WS_COMPONENT': (
        'espressif__esp_websocket_client', '1.8.0', 'Apache-2.0',
        '4681e4473bc1ec0f2ca2fc1a0e2cffc5d846d82ee06c0b1b6e86ac9bff7b7b89',
        ['esp_websocket_client.c', 'include/esp_websocket_client.h']),
    'ESP_CJSON_COMPONENT': (
        'espressif__cjson', '1.7.19~2', 'MIT',
        'aa07cb0a25b584460b3dd4119384af41bbec0ddc49c0efa0cbd015cbb439f9d3',
        ['cJSON/cJSON.c', 'cJSON/cJSON.h', 'cJSON/cJSON_Utils.c',
         'cJSON/cJSON_Utils.h', 'cJSON/LICENSE']),
}


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def copy_files(src, dst, names):
    for name in names:
        target = dst / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy(src / name, target)


def dependencies(root):
    records = {}
    for var, (name, version, licence, expected, files) in INPUTS.items():
        source = Path(os.environ[var])
        checks = source / 'CHECKSUMS.json'
        if digest(checks) != expected:
            sys.exit(f'{var}: need the original {name} {version} registry archive')
        entries = {e['path']: e['hash'] for e in json.loads(checks.read_text())['files']}
        names = ['CMakeLists.txt', 'Kconfig', 'LICENSE', *files]
        for rel in [*names, 'idf_component.yml']:
            if digest(source / rel) != entries[rel]:
                sys.exit(f'{name}: unexpected source: {rel}')
        meta = (source / 'idf_component.yml').read_text()
        commit = re.search(r'commit_sha: ([a-f0-9]{40})', meta)[1]
        records[name] = dict(version=version, license=licence, commit=commit, checksums_sha256=expected)
        copy_files(source, root / 'sdk/components' / name, names)
        shutil.copyfile(source / 'LICENSE', root / 'licenses' / (name + '.txt'))
    return records


def stage(root, idf):
    sdk = root / 'sdk'
    core = SOURCE / 'components/vfs_voice'
    headers = ['audio_stream.hpp', 'vfs_device.hpp', 'vfs_session.hpp']
    copy_files(HERE, sdk, ['CMakeLists.txt', 'sdkconfig.defaults', 'build.sh'])
    copy_files(core, sdk / 'components/vfs_voice', ['CMakeLists.txt', 'session.cpp', 'device.cpp', 'ws_inbox.hpp', 'ws_writer.hpp'])
    for dst in (root / 'include', sdk / 'components/vfs_voice/include'):
        copy_files(core / 'include', dst, headers)
    copy_files(SOURCE / 'example/main', sdk / 'optional_ui',
               ['call_screen.cpp', 'call_screen.hpp', 'display_task.cpp', 'display_task.hpp'])
    afe = SOURCE / 'components/vfs_afe'
    afe_headers = ['afe_pipeline.hpp', 'afe_audio.hpp', 'esp_sr.hpp']
    copy_files(afe, sdk / 'optional_afe/vfs_afe', ['CMakeLists.txt', 'afe_audio.cpp', 'esp_sr.cpp',
                                                  *['include/' + h for h in afe_headers]])
    copy_files(afe / 'include', root / 'include', afe_headers)
    copy_files(HERE, sdk / 'optional_afe', ['cjson/CMakeLists.txt'])
    copy_files(HERE, root, ['verify.py'])
    (root / 'licenses').mkdir()
    shutil.copyfile(idf / 'LICENSE', root / 'licenses/ESP-IDF.txt')
    return dependencies(root)


def build(root, afe):
    sdk = root / 'sdk'
    subprocess.run(['./build.sh'], cwd=sdk, check=True, env=dict(os.environ, VFS_AFE=str(int(afe))))
    out = sdk / ('.build-afe' if afe else '.build')
    flags = set((out / 'sdkconfig').read_text().splitlines())
    required = {'CONFIG_IDF_TARGET="esp32s3"', 'CONFIG_ESPTOOLPY_FLASHSIZE="16MB"',
                'CONFIG_SPIRAM=y', 'CONFIG_SPIRAM_MODE_OCT=y', 'CONFIG_WS_TRANSPORT=y',
                'CONFIG_MBEDTLS_HAVE_TIME_DATE=y', 'CONFIG_CJSON_NESTING_LIMIT=24'}
    if not required <= flags:
        sys.exit('Unexpected SDK profile: ' + str(sorted(required - flags)))
    if afe:
        required.update({'CONFIG_SR_NSN_WEBRTC=y', 'CONFIG_SR_MN_CN_NONE=y', 'CONFIG_SR_MN_EN_NONE=y'})
        if (not required <= flags or any(s.startswith('CONFIG_SR_WN_') and s.endswith('=y') for s in flags)
                or 'CONFIG_PARTITION_TABLE_CUSTOM=y' in flags):
            sys.exit('Unexpected SR model or partition selection')
        vendor = Path(os.environ['ESP_SR_COMPONENTS'])
        for component in ('esp-sr', 'esp-dsp'):
            shutil.copyfile(vendor / ('espressif__' + component) / 'LICENSE',
                            root / 'licenses' / (component.upper() + '.txt'))
    target = 'vfs_afe' if afe else 'vfs_voice'
    lib = root / ('lib' + target + '.a')
    subprocess.run(['xtensa-esp-elf-objcopy', '--strip-debug',
                    out / 'esp-idf' / target / lib.name, lib], check=True)
    members = subprocess.check_output(['xtensa-esp-elf-ar', 't', lib], text=True).splitlines()
    wanted = ['afe_audio.cpp.obj', 'esp_sr.cpp.obj'] if afe else ['device.cpp.obj', 'session.cpp.obj']
    if sorted(members) != wanted:
        sys.exit('Unexpected SDK objects: ' + str(members))
    # Only the temporary build owned by this packaging invocation is removed.
    shutil.rmtree(out)


def main():
    for var in ('IDF_PATH', *INPUTS):
        if not os.environ.get(var):
            sys.exit('Set ' + var + ' before packaging')
    idf = Path(os.environ['IDF_PATH'])
    version = (idf / 'components/esp_common/include/esp_idf_version.h').read_text()
    idf_ver = '.'.join(re.search(r'ESP_IDF_VERSION_' + part + r'\s+(\d+)', version)[1]
                       for part in ['MAJOR', 'MINOR', 'PATCH'])
    gcc = subprocess.check_output(['xtensa-esp-elf-g++', '-dumpfullversion'], text=True).strip()
    if idf_ver != '6.1.0' or gcc != '15.2.0':
        sys.exit('Use ESP-IDF 6.1.0 and Xtensa GCC 15.2.0 for the distribution')
    OUTPUT.parent.mkdir(exist_ok=True)
    if OUTPUT.is_symlink() or OUTPUT.parent.is_symlink():
        sys.exit('Refusing a linked distribution path')
    with tempfile.TemporaryDirectory(prefix='.esp32-', dir=OUTPUT.parent) as tmp:
        root = Path(tmp) / 'esp32'
        deps = stage(root, idf)
        use_afe = os.environ.get('VFS_AFE', '0')
        if use_afe not in ('0', '1'):
            sys.exit('VFS_AFE must be 0 or 1')
        build(root, False)
        if use_afe == '1':
            build(root, True)
        meta = dict(
            name='Botinkit-Voice', kind='component-sdk', profile='esp32s3-16m-8m',
            flashable=False, images=[], board=None, display=None, touch=None, codec=None, pmu=None,
            observed=dict(source='operator flash-id', target='esp32s3', package='QFN56',
                          revision='v0.2', flash_bytes=16*1024*1024, jedec='20 40 18',
                          flash_type='Quad 3.3V', psram_bytes=8*1024*1024, psram='AP_3v3'),
            build=dict(target='esp32s3', idf=idf_ver, gcc=gcc, flash_size='16MB',
                       psram_mode='OCT', psram_initialization_verified=False, components=deps),
            afe=dict(default=False, included_library=use_afe == '1', reference_verified=False,
                     vendor_libraries_bundled=False, model_partition=False, vfs_uplink_hz=16000,
                     required_input='verified synchronous MR at 16000 Hz', playback_hz=24000, mode='VC_LOW_COST',
                     algorithms=['VOIP_LOW_COST AEC', 'WebRTC NS'],
                     dependencies={k: v[0] for k, v in AFE_INPUTS.items()},
                     license='ESPRESSIF MIT (Espressif products only)',
                     esp_dsp_license='Apache-2.0',
                     dl_fft_license='MIT (https://github.com/espressif/esp-dl/blob/'
                                    '1ab1e264d4270bfad6a45760ea19273dca0cedfc/LICENSE)'),
            ui=dict(path='sdk/optional_ui', requires='LVGL 9.5 + board display/touch binding', linked=False))
        (root / 'manifest.json').write_text(json.dumps(meta, indent=2) + '\n')
        sums = ''.join(f'{digest(f)}  {f.relative_to(root)}\n' for f in sorted(root.rglob('*')) if f.is_file())
        (root / 'SHA256SUMS').write_text(sums)
        subprocess.run([sys.executable, '-B', 'verify.py'], cwd=root, check=True)
        if not OUTPUT.exists():
            root.rename(OUTPUT)
        elif (OUTPUT / 'SHA256SUMS').is_file() and (OUTPUT / 'SHA256SUMS').read_text() == sums:
            subprocess.run([sys.executable, '-B', HERE / 'verify.py', OUTPUT], check=True)
        else:
            sys.exit('dist/esp32 has different contents. Move it aside before rebuilding.')
    print('Verified dist/esp32 (component SDK only)')


if __name__ == '__main__':
    main()
