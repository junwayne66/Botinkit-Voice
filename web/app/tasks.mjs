const states={waiting:'等待挂断',scheduled:'已安排',running:'执行中',done:'已完成',
  interrupted:'已中断',cancelled:'已取消',failed:'未完成'}

export function initTasks(bridge) {
  const $=id=>document.getElementById(id)
  const panel=$('taskPanel'), btn=$('tasks'), offer=$('taskOffer')
  const send=(op,key='')=>bridge.postMessage({op:'task.'+op,id:crypto.randomUUID(),key})
  let proposal, expiry, check, revision=0, connected=false
  const watching=new Set(), opened=new Map()
  const activity=$('toolActivity')
  const tools={read_text_file:'读取文件',list_directory:'查看目录',browser_navigate:'浏览网页',browser_search:'网页搜索'}
  const browserFailure={launch:'浏览器未启动',navigation:'网页未载入',focus:'窗口未前置',snapshot:'网页读取失败',verification:'需要验证',results:'未读到结果'}
  function tool(m) {
    const name=tools[m.name]
    if (!name) return
    if (m.type==='tool.started') {
      btn.textContent=name+'…'
      return
    }
    const line=document.createElement('p'), label=document.createElement('span')
    const stage=m.code?.split('_')[0]
    const failure=Object.hasOwn(browserFailure,stage)?browserFailure[stage]:'未完成'
    label.textContent=(m.ok?'已完成':failure)+' · '+m.duration_ms+' ms'
    line.append(name,label)
    activity.prepend(line)
    if (activity.childElementCount>4) activity.lastElementChild.remove()
    if (m.background) {
      if (btn.textContent===name+'…') btn.textContent='任务'
      return
    }
    btn.textContent=m.ok?'任务':'查询未完成'
    $('taskStatus').textContent=''
  }
  btn.hidden=false
  btn.onclick=()=>{panel.showModal(); refresh()}
  $('closeTasks').onclick=()=>panel.close()
  panel.onclose=()=>{ opened.clear(); $('taskList').replaceChildren(); $('taskStatus').textContent='' }

  function row(item) {
    if (opened.has(item.id)) return opened.get(item.id)
    const div=document.createElement('div'), label=document.createElement('span')
    const timer=item.kind==='set_timer'
    const time=new Date(timer?item.due:item.created_ms).toLocaleString('zh-CN',{
      month:'numeric',day:'numeric',hour:'2-digit',minute:'2-digit',second:'2-digit',hour12:false})
    label.textContent=(timer?'计时 ':'笔记 ')+time+' · '+states[item.state]
    div.append(label)
    const read=!timer && item.state==='done'
    if (!read && !['waiting','scheduled'].includes(item.state)) return div
    const action=document.createElement('button')
    action.textContent=read?'查看':'取消任务'
    action.onclick=async()=>{
      action.disabled=true
      try {
        if (read) {
          const {text}=await send('read',item.id)
          if (!panel.open) return
          const p=document.createElement('p')
          p.textContent=text
          action.replaceWith(p)
          opened.set(item.id,div)
          if (!div.isConnected) refresh()
        } else {
          const result=await send('cancel',item.id)
          if (!result.cancelled) $('taskStatus').textContent='任务状态已更新'
          refresh()
        }
      } catch { action.disabled=false; $('taskStatus').textContent='操作未完成' }
    }
    div.append(action)
    return div
  }

  async function refresh() {
    const n=++revision
    clearTimeout(check)
    try {
      const {tasks}=await send('list')
      if (revision!==n) return
      let next=Infinity
      const visible=new Set(tasks.map(t=>t.id))
      for (const id of watching) if (!visible.has(id)) watching.delete(id)
      for (const t of tasks) {
        if (t.state==='waiting') {
          watching.add(t.id)
          if (!connected) next=Math.min(next,1500)
          continue
        }
        if (t.state==='scheduled' || t.state==='running') {
          watching.add(t.id)
          next=Math.min(next,Math.max(0,(t.due||0)-Date.now())+650)
        } else if (watching.delete(t.id)) {
          btn.textContent=t.state==='done'?(t.kind==='set_timer'?'计时结束':'笔记已存'):states[t.state]
        }
      }
      if (Number.isFinite(next)) check=setTimeout(refresh,next)
      if (!panel.open) return
      $('taskList').replaceChildren(...tasks.map(row))
      $('taskStatus').textContent=tasks.length || activity.childElementCount?'':'暂无任务'
      btn.textContent='任务'
    } catch {
      if (panel.open) $('taskStatus').textContent='任务暂不可用'
    }
  }

  function dismiss() {
    clearTimeout(expiry)
    proposal=null
    offer.hidden=true
    $('confirmTask').onclick=$('declineTask').onclick=null
  }

  function event(socket,m) {
    if (m.type==='task.listed') {
      btn.textContent='查看任务'
      refresh()
    }
    if (m.type==='task.dismissed' && proposal===m.proposal_id) dismiss()
    if (m.type==='task.rejected') btn.textContent='任务未受理'
    if (m.type==='task.accepted') {
      watching.add(m.task.id)
      btn.textContent=states[m.task.state]
      refresh()
    }
    if (m.type!=='task.proposed' || m.draft.kind!=='set_timer') return
    dismiss()
    const {draft,proposal_id,turn_id}=m
    proposal=proposal_id
    $('confirmTask').textContent='开始计时 · '+draft.seconds+' 秒'
    function respond(accept) {
      if (proposal!==proposal_id) return
      dismiss()
      socket.send('task.confirm',{proposal_id,turn_id,accept})
    }
    $('confirmTask').onclick=()=>respond(true)
    $('declineTask').onclick=()=>respond(false)
    expiry=setTimeout(()=>respond(false),m.ttl_ms)
    offer.hidden=false
  }
  refresh()
  return {event,tool,begin() { connected=true; activity.replaceChildren() },end() {
    connected=false
    if (btn.textContent.endsWith('…')) btn.textContent='任务'
    dismiss()
    clearTimeout(check)
    if (watching.size) check=setTimeout(refresh,650)
  }}
}
