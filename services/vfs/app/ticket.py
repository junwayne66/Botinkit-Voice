"""SSH operators issue device-bound, single-use admission tickets via compose exec."""
from pathlib import Path
import hashlib,os,re,secrets,sys,time

ROOT=Path('/tmp/admit')
TTL=300

def digest(device,token):
    return hashlib.sha256((device+':'+token).encode()).hexdigest()

def issue(device,root=ROOT):
    if not re.fullmatch(r'[A-Za-z0-9_.-]{1,64}',device):
        raise ValueError('invalid device')
    root.mkdir(exist_ok=True,mode=0o700)
    for entry in root.glob('*.ticket'):
        if time.time()-entry.stat().st_mtime>TTL:
            entry.unlink(missing_ok=True)
    token=secrets.token_urlsafe(32)
    (root/(digest(device,token)+'.ticket')).touch(mode=0o600,exist_ok=False)
    return token

def redeem(device,token,root=ROOT):
    if not device or not token:
        return False
    f=root/(digest(device,token)+'.ticket')
    try:
        age=time.time()-f.stat().st_mtime
        f.unlink()
        return 0<=age<TTL
    except FileNotFoundError:
        return False

if __name__=='__main__':
    if sys.stdout.isatty():
        sys.exit('redirect to a private file')
    print(issue(sys.argv[1]))
