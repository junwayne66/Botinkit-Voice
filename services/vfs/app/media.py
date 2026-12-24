"""vfs.v1: sampling clocks are independent in each direction."""
import audioop
import struct

HEADER=struct.Struct('<BBBBHHII')
class Invalid(ValueError):
    pass

def frame(epoch,seq,pcm,ms):
    flags=int(seq==0) | (2 if len(pcm)<960 else 0)
    return HEADER.pack(18,0,flags,0,epoch,seq&65535,seq*480,ms&0xffffffff)+pcm

class Capture:
    def __init__(self,epoch,ts):
        self.epoch,self.ts=epoch,ts
        self.seq=self.silent=0
        self.buf=bytearray()

    def feed(self,b):
        if not 18<=len(b)<=656 or len(b)%2:
            raise Invalid('bad_frame')
        typ,codec,flags,rsv,epoch,seq,ts,_=HEADER.unpack_from(b)
        if typ!=17 or codec or rsv or flags&~3 or (len(b)<656 and not flags&2):
            raise Invalid('bad_header')
        if epoch!=self.epoch or ((seq-self.seq)&65535)>=32768:
            return
        if self.seq!=seq or ts!=self.ts:
            raise Invalid('input_gap')
        if len(self.buf)+len(b)-16>60*32000:
            raise Invalid('utterance_too_long')
        data=b[16:]
        self.seq=(seq+1)&65535
        self.ts=(ts+len(data)//2)&0xffffffff
        if audioop.rms(data,2)>=500:
            self.silent=0
        elif self.buf:
            self.silent+=len(data)//2
        else:
            return
        self.buf.extend(data)
        if self.silent>=7680:
            return self.take()

    def take(self):
        if not self.buf:
            return
        segment=(bytes(self.buf),(self.ts-self.silent-1)&0xffffffff)
        self.buf.clear()
        self.silent=0
        return segment
