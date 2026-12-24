// Each turn occupies one pair of lines. Text never becomes HTML.
export class Subtitles {
  constructor(root,assistant='助手') {
    this.root=root
    this.assistant=assistant
    this.resumeAt=0
    for (const e of ['wheel','touchmove','pointerdown','keydown']) {
      root.addEventListener(e,()=>{this.resumeAt=performance.now()+5000},{passive:true})
    }
  }

  reset() {
    clearTimeout(this.timer)
    this.discussion=false
    this.root.replaceChildren()
    this.rows=[]
    this.next=null
    this.resumeAt=0
  }

  line(row,who,text,style) {
    if (!row[who]) {
      const line=document.createElement('div')
      line.dataset.turn=row.id
      const name=document.createElement('b')
      name.textContent=who==='user'?'你':this.assistant
      line.append(name,document.createElement('p'))
      if (who==='user') {
        row.badge=name
        row.element.prepend(line)
      } else row.element.append(line)
      row[who]=line
    }
    const line=row[who]
    line.className=who+' '+style
    line.lastElementChild.textContent=text
    if (performance.now()>=this.resumeAt) this.root.scrollTop=this.root.scrollHeight
  }

  turn(id) {
    let row=this.rows.find(r=>r.id===id)
    if (row) return row
    row={id,revision:-1,element:document.createElement('div')}
    row.element.className='pair'
    this.root.append(row.element)
    this.rows.push(row)
    const limit=this.discussion?12:2
    while (this.rows.length>limit) this.rows.shift().element.remove()
    return row
  }

  // VFS offsets count Unicode scalars in the final text. Reject any hole
  // or overlap as one unit so a bad boundary cannot move a member label.
  split(row,m,allowNames) {
    const spans=m.speaker_spans, chars=Array.from(m.text)
    if (!Array.isArray(spans) || spans.length<2 || spans.length>6) return
    let cursor=0
    const lines=[]
    for (const {from,to,speaker,speaker_name} of spans) {
      if (from!==cursor || !Number.isInteger(to) || to<=from || to>chars.length) return
      cursor=to
      const line=document.createElement('div'), badge=document.createElement('b'), text=document.createElement('p')
      line.className='user'
      line.dataset.turn=row.id
      badge.className='speaker'
      const known=/^[A-Z]$/.test(speaker)
      badge.textContent=known ? (allowNames && speaker_name || '发言人 '+speaker) : '未归属'
      badge.title=badge.textContent
      text.textContent=chars.slice(from,to).join('')
      line.append(badge,text)
      lines.push(line)
    }
    if (cursor!==chars.length) return
    row.user.className='sourceList'
    row.user.replaceChildren()
    row.user.append(...lines)
    row.split=true
    if (performance.now()>=this.resumeAt) this.root.scrollTop=this.root.scrollHeight
  }

  input(m,who,allowNames=false) {
    const final=m.type.endsWith('.completed')
    const id=m.turn_id, rev=m.revision??0
    if (!id || !Number.isInteger(rev) || rev<0 || typeof m.text!=='string') return
    const row=this.turn(id)
    if (row.closed || rev<row.revision || (rev===row.revision && !final) || (row.final && (!final || row.revision===rev))) return
    row.revision=rev
    row.final=final
    if (!m.text && !final) { row.user?.remove();row.user=null;return }
    const corrected=!!(final && row.user && row.user.lastElementChild.textContent!==m.text)
    if (row.split) { row.user.remove(); row.user=null; row.split=false }
    this.line(row,'user',m.text,final?'':'partial')
    if (who) {
      const badge=row.badge
      badge.className='speaker'
      badge.textContent=who
      badge.title=who
      if (final && m.speaker_spans) this.split(row,m,allowNames)
    }
    return {revision:rev,final,corrected}
  }

  discardDraft() {
    for (const row of this.rows) {
      if (!row.final && row.user) {
        row.user.remove()
        row.user=null
      }
    }
  }

  start(m) {
    const row=this.turn(m.turn_id)
    this.next={row,follow:m.purpose==='follow_up',parts:[],text:'',seen:new Set()}
  }

  transcript(m) {
    if (!this.next) return
    if (m.event_id) {
      if (this.next.seen.has(m.event_id)) return
      this.next.seen.add(m.event_id)
    }
    const text=m.type.endsWith('.done')?m.transcript:m.delta
    if (!text || typeof text!=='string') return
    if (m.type.endsWith('.done')) {
      if (this.next.parts.some(p=>p.offset>0)) return
      this.next.parts=[]
    }
    this.next.parts.push({text,offset:m.audio_offset_ms??0})
  }

  advance(ms) {
    const current=this.next
    if (!current) return
    const text=current.parts.filter(p=>p.offset<=ms).map(p=>p.text).join('')
    if (text && current.text!==text) {
      current.text=text
      this.line(current.row,'bot',text,'current')
    }
  }

  stop(reason) {
    if (!this.next) return
    const {row,follow}=this.next
    this.next=null
    row.closed=!follow
    if (!row.bot) return
    row.bot.classList.remove('current')
    const cut=row.bot
    if (follow) row.bot=null
    if (reason==='done') return
    // No word timing in the current cascade. Do not invent a played prefix.
    cut.classList.add('cut')
    setTimeout(()=>cut.remove(),1500)
  }

  end(normal) {
    if (!normal) return this.reset()
    this.timer=setTimeout(()=>this.reset(),5000)
  }
}
