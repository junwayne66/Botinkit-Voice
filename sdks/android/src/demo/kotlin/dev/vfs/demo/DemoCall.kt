package dev.vfs.demo

import android.app.Activity
import android.os.Handler
import android.os.Looper
import android.util.Log
import dev.vfs.android.*
import java.io.File
import java.net.InetSocketAddress
import java.net.Socket
import java.util.concurrent.Executors

internal data class DemoState(
    val active:Boolean=false, val connected:Boolean=false, val muted:Boolean=false,
    val listeningOnly:Boolean=false, val error:String="", val user:String="",
    val final:Boolean=false, val answer:String="", val board:String="", val playing:Boolean=false,
    val level:Int=0, val live:Boolean=false
)

private const val TAG="VoiceDemo"

internal object DemoCall {
    private val main=Handler(Looper.getMainLooper())
    private val io=Executors.newSingleThreadExecutor()
    private var run: Script?=null
    var observer: ((DemoState)->Unit)?=null
    var state=DemoState()
        private set(value) { field=value; observer?.invoke(value) }

    fun start(activity:Activity) {
        if(state.active) return
        state=DemoState(active=true)
        val dir=activity.filesDir
        val assets=activity.assets
        val session=Script()
        run=session
        io.execute {
            try {
                val lines=File(dir,"local").readLines()
                val live=lines[0]=="live"
                session.inputs=if(live) listOf("1","q2").map { File(dir,"$it.pcm").readBytes() }
                    else (0..5).map { i -> assets.open("$i.pcm").use { it.readBytes() } }
                val config=VoiceConfig("wss://127.0.0.1:19445/vfs",lines[1],ticket(lines[2],"issue"),
                    File(dir,"ca").readBytes(),true) { ticket(lines[2],"resume") }
                main.post {
                    if(run!==session) return@post
                    val nativeClock=live || lines[0]=="native"
                    state=state.copy(live=live)
                    try {
                        VoiceCalls.open(activity, VoiceCalls.Request(config,session::status,session::update) { native ->
                            session.capture(if(nativeClock) native else null)
                        })
                    } catch (_:Exception) { session.status(VoiceState.CONNECTION_FAILURE) }
                }
            } catch (_:Exception) { main.post { session.status(VoiceState.CONNECTION_FAILURE) } }
        }
    }

    private fun ticket(cap:String, kind:String):String = Socket().use {
        it.connect(InetSocketAddress("127.0.0.1",19446),1200)
        it.soTimeout=2500
        it.getOutputStream().write("$cap $kind\n".toByteArray())
        checkNotNull(it.getInputStream().bufferedReader().readLine())
    }

    fun mute(value:Boolean) = VoiceCalls.setMuted(value)
    fun hangup() {
        if (VoiceCalls.current.get()==null) run?.status(VoiceState.CLOSED) else VoiceCalls.hangup()
    }

    private class Script {
        lateinit var inputs:List<ByteArray>
        private val silence=ByteArray(640)
        private var next=0
        private var pcm=silence
        private var pos=640
        private var responses=0
        private var resumed=false
        private var ask=false
        private var interrupted=false

        // Only the emulator host can select a fixture clock. Neither mode forwards mic samples.
        fun capture(native:CapturePort?) = object : CapturePort {
            private var seq=0L
            private var due=0L

            override fun record(enabled:Boolean) {
                native?.record(enabled)
                if (native!=null) Log.i(TAG,"nativeRecord=$enabled frames=$seq")
                if (!enabled) synchronized(this@Script) { pos=pcm.size }
                seq=0
                due=monoMs()+20
            }

            override fun poll(epoch:Int):ByteArray? {
                if (native!=null) {
                    val packet=native.poll(epoch) ?: return null
                    if (seq++ % 100 == 0L) Log.i(TAG,"nativeFrame epoch=$epoch seq=${seq-1}")
                    frame().copyInto(packet,16)
                    return packet
                }
                val time=monoMs()
                if(time<due) return null
                // Don't fill a delayed tick with invented silence or burst old packets.
                due=maxOf(due+20,time+8)
                return uplink(frame(),epoch,seq++,time)
            }
        }

        @Synchronized private fun frame():ByteArray {
            if(pos>=pcm.size) return silence
            val packet=ByteArray(640)
            pcm.copyInto(packet,0,pos,minOf(pos+640,pcm.size))
            pos+=640
            return packet
        }

        private fun later(ms:Long,block:()->Unit) {
            main.postDelayed({
                if(run===this && !interrupted) {
                    if(state.muted || !state.connected) later(200,block) else block()
                }
            },ms)
        }

        private fun play(index:Int,delay:Long):Unit = later(delay) {
            if(index!=next || index>=inputs.size) return@later
            synchronized(this) { pcm=inputs[next++]; pos=0 }
            Log.i(TAG,"sample=$next")
            if(!state.live && index==2) play(3,1800)
        }

        fun status(s:VoiceState) {
            if(run!==this) return
            Log.i(TAG,"state=$s")
            state=when(s) {
                VoiceState.CONNECTING -> state.copy(connected=false,level=0)
                VoiceState.LISTENING -> state.copy(connected=true,muted=false)
                VoiceState.MUTED -> state.copy(muted=true,level=0)
                VoiceState.AEC_UNAVAILABLE -> state
                else -> {
                    run=null
                    DemoState(error=when(s) {
                        VoiceState.CLOSED -> ""
                        VoiceState.AUDIO_FAILURE -> "音频已中断"
                        else -> "连接失败"
                    })
                }
            }
        }

        fun update(e:VoiceUpdate) {
            if(run!==this) return
            if(e.type!="level") Log.i(TAG,"${e.type} epoch=${e.epoch} rev=${e.revision} turn=${e.turn.hashCode()} final=${e.final} reason=${e.reason} policy=${e.policy} playedMs=${e.playedMs} chars=${e.text.length}"+
                if(!state.live && e.type=="caption") " sampleText=${e.text}" else "")
            when(e.type) {
                "gap" -> {
                    // The scripted ASR consumes segments in order. Never advance a broken fixture.
                    interrupted=true
                    state=state.copy(user=if(state.final) state.user else "",level=0,error="采集中断")
                }
                "level" -> state=state.copy(level=e.level)
                "ready" -> {
                    state=state.copy(listeningOnly=e.policy=="listen_only")
                    if(e.reason=="resume") { resumed=true; play(5,700) }
                    else play(0,700)
                }
                "caption" -> if (!interrupted) state=state.copy(user=e.text,final=e.final,
                    answer=if(state.playing) state.answer else "")
                "answer" -> state=state.copy(answer=e.text)
                "board" -> state=state.copy(board=e.text)
                "response" -> {
                    state=state.copy(answer="")
                    responses++
                    ask=e.reason=="follow_up"
                }
                "playing" -> {
                    state=state.copy(playing=true)
                    when {
                        state.live && responses==1 -> play(1,280)
                        !state.live && ask -> play(1,1300)
                        !state.live && next==2 -> play(2,900)
                    }
                }
                "stop" -> {
                    state=state.copy(playing=false,answer=if(e.reason=="done") state.answer else "")
                    if(!state.live && next==4 && e.reason=="done") play(4,800)
                }
                "policy" -> {
                    state=state.copy(listeningOnly=e.policy=="listen_only")
                    if(!state.live && next==5 && !resumed) later(1200) {
                        if(!resumed) VoiceCalls.current.get()?.dispatch?.invoke("drop")
                    }
                }
            }
        }
    }
}
