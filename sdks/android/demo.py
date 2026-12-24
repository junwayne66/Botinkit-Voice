"""Offline build of the opt-in Android Emulator host. No device credentials in the APK."""
import secrets
from build import android, compile_kt, env, java, jvm, libs, os, out, root, run, sdk, tmp, zipfile

def package():
    main = out/'classes.jar'
    demo = out/'demo.jar'
    compile_kt('main', main, [])
    compile_kt('demo', demo, [str(main)], ['-Xfriend-paths='+str(main)])
    run(*jvm, '-cp',sdk/'build-tools/37.0.0/lib/d8.jar','com.android.tools.r8.D8',
        '--min-api','31','--lib',android,'--output',tmp/'demo.zip',main,demo,*libs)
    xml = (root/'src/main/AndroidManifest.xml').read_text().replace('package="dev.vfs.android"','package="dev.vfs.demo"')
    xml = xml.replace('<application>', '''<application android:label="Botinkit Voice" android:theme="@android:style/Theme.Material.NoActionBar"
            android:debuggable="true" android:allowBackup="false" android:usesCleartextTraffic="false">
        <activity android:name=".CallActivity" android:exported="true" android:launchMode="singleTop">
            <intent-filter>
                <action android:name="android.intent.action.MAIN"/>
                <category android:name="android.intent.category.LAUNCHER"/>
            </intent-filter>
        </activity>''')
    tools=sdk/'build-tools/35.0.0'
    (tmp/'AndroidManifest.xml').write_text(xml)
    run(tools/'aapt2','link','-I',android,'--target-sdk-version','35','--manifest',tmp/'AndroidManifest.xml','-o',tmp/'raw.apk')
    with zipfile.ZipFile(tmp/'raw.apk','a') as z,zipfile.ZipFile(tmp/'demo.zip') as src:
        for k in src.namelist():
            if k.endswith('.dex'):
                z.writestr(k,src.read(k))
        for i, phrase in enumerate(('我想去','北京，怎么走？','嗯','为什么','先听我说','今天下午我准备去公园')):
            run('/usr/bin/say','-v','Tingting','-r','195','-o',tmp/'demo.aiff',phrase)
            run('ffmpeg','-v','error','-y','-i',tmp/'demo.aiff','-ac','1','-ar','16000','-f','s16le',tmp/'demo.pcm')
            z.write(tmp/'demo.pcm','assets/'+str(i)+'.pcm')
    run(tools/'zipalign','-f','4',tmp/'raw.apk',tmp/'aligned.apk')
    signing=out/'local-demo'
    signing.mkdir(mode=0o700,exist_ok=True)
    key=signing/'debug.p12'
    pw=signing/'pw'
    if not key.exists():
        pw.write_text(secrets.token_hex(24))
        env['DEBUG_STORE_PASS']=pw.read_text()
        run(java.parent/'keytool','-genkeypair','-alias','debug','-keystore',key,'-storepass:env','DEBUG_STORE_PASS',
            '-keyalg','RSA','-keysize','2048','-validity','365','-dname','CN=Local Android Emulator')
    env['DEBUG_STORE_PASS']=pw.read_text()
    apk=out/'Botinkit-Voice-demo.apk'
    run(tools/'apksigner','sign','--ks',key,'--ks-pass','env:DEBUG_STORE_PASS','--out',apk,tmp/'aligned.apk')
    run(tools/'apksigner','verify',apk)
    print(apk)

if __name__=='__main__':
    os.umask(0o077)
    package()
