"""Regenerate portable protocol vectors. No device, gateway or model access."""
from pathlib import Path
import struct,json
folder=Path(__file__).parent
for name,kind,epoch,seq,ts,n in [('uplink',17,0,0,0,320),('downlink',18,1,0,0,480),('tail',18,1,1,480,64)]:
    head=struct.pack('<BBBBHHII',kind,0,1 if not seq else 2,0,epoch,seq,ts,1000)
    (folder/(name+'.bin')).write_bytes(head+struct.pack(f'<{n}h',*range(-n//2,n//2)))
