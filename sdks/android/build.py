"""Offline Android AAR build. Inputs are SDK 35 and local cached Maven artifacts."""
import hashlib
import os
import subprocess
import sys
import zipfile
from pathlib import Path

root = Path(__file__).resolve().parent
os.chdir(root)
home = Path.home()
sdk = Path(os.environ.get('ANDROID_HOME', os.environ.get('ANDROID_SDK_ROOT', home/'Library/Android/sdk')))
cache = Path(os.environ.get('GRADLE_USER_HOME', home/'.gradle'))/'caches/modules-2/files-2.1'
java = Path(os.environ['JAVA_HOME'])/'bin/java' if os.environ.get('JAVA_HOME') else 'java'
out = root/'build'
tmp = out/'tmp'
tmp.mkdir(parents=True, exist_ok=True)
env = dict(os.environ, TMPDIR=str(tmp))
android = sdk/'platforms/android-35/android.jar'

def jar(group, name, version):
    path = cache/group/name/version
    files = sorted(path.glob('*/%s-%s.jar' % (name, version)))
    if not files:
        sys.exit('Missing cached jar: ' + str(path))
    return str(files[0])

def kotlin(name, version='2.1.20'):
    return jar('org.jetbrains.kotlin', 'kotlin-'+name, version)

stdlib = kotlin('stdlib')
annotations = jar('org.jetbrains', 'annotations', '13.0')
compiler = [kotlin('compiler-embeddable'), kotlin('script-runtime'), kotlin('daemon-embeddable'),
            kotlin('reflect', '1.6.10'), stdlib, annotations,
            jar('org.jetbrains.intellij.deps', 'trove4j', '1.0.20200330'),
            jar('org.jetbrains.kotlinx', 'kotlinx-coroutines-core-jvm', '1.8.0')]
libs = [stdlib, annotations, jar('com.squareup.okhttp3', 'okhttp', '4.12.0'),
        jar('com.squareup.okio', 'okio-jvm', '3.6.0'), jar('com.google.code.gson', 'gson', '2.11.0')]
tests = [jar('junit', 'junit', '4.13.2'), jar('org.hamcrest', 'hamcrest-core', '1.3')]
jvm = [
    str(java), '-Djava.io.tmpdir='+str(tmp), '-XX:-UsePerfData', '-Xmx768m']
def run(*args):
    subprocess.run(list(map(str,args)), check=True, env=env)

def compile_kt(base, target, deps, extra=()):
    sources = sorted((root/'src'/base).rglob('*.kt'))
    run(*jvm, '-cp', os.pathsep.join(compiler), 'org.jetbrains.kotlin.cli.jvm.K2JVMCompiler',
        '-no-stdlib', '-no-reflect', '-no-jdk', '-jvm-target', '1.8', '-module-name', 'vfs_android', *extra,
        '-cp', os.pathsep.join([str(android),*libs,*deps]), '-d', target, *sources)
    return sources

def archive(path, files):
    with zipfile.ZipFile(path, 'w') as z:
        for name, data in files:
            z.writestr(zipfile.ZipInfo(name), data, compress_type=zipfile.ZIP_DEFLATED)

def build():
    main = out/'classes.jar'
    check = out/'checks.jar'
    # Compile the actual release classes. Tests use the same jar as a Kotlin friend module.
    compile_kt('main', main, [])
    sources = compile_kt('test', check, [str(main),*tests], ['-Xfriend-paths='+str(main)])
    run(*jvm, '-cp', os.pathsep.join([str(check), str(main), *libs,*tests]),
        'org.junit.runner.JUnitCore', *['dev.vfs.android.'+p.stem for p in sources if p.stem.endswith('Test')])
    manifest = Path('src/main/AndroidManifest.xml')
    run(sdk/'build-tools/35.0.0/aapt2','link','--static-lib','-I',android,'--manifest',manifest,
        '-o',tmp/'manifest.ap_')
    run(*jvm, '-cp',sdk/'build-tools/37.0.0/lib/d8.jar','com.android.tools.r8.D8',
        '--min-api','31','--lib',android,'--output',tmp/'smoke-dex.zip',main,*libs)
    repo = out/'repo/dev/vfs/vfs-android/0.1.0'
    repo.mkdir(parents=True,exist_ok=True)
    aar = repo/'vfs-android-0.1.0.aar'
    archive(aar, [('AndroidManifest.xml',manifest.read_bytes()),('classes.jar',main.read_bytes()),('R.txt',b'')])
    aar.with_suffix('.pom').write_bytes(Path('pom.xml').read_bytes())
    print(aar.relative_to(root), hashlib.sha256(aar.read_bytes()).hexdigest())

if __name__ == '__main__':
    build()
