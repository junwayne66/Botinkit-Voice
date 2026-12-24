import http.client,json,os,ssl,sys
conn=http.client.HTTPSConnection(os.environ['VFS_BIND'],38102,timeout=4,
                                 context=ssl.create_default_context(cafile='/tmp/vfs.crt'))
conn.request('GET','/ready' if '--ready' in sys.argv else '/health')
r=conn.getresponse()
if r.status!=200:sys.exit('unavailable')
print(json.dumps(json.load(r)))
