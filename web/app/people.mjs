// Only the native host can manage the VFS roster. No browser storage or profile vectors.
export function initPeople(bridge) {
  const $=id=>document.getElementById(id), dialog=$('people')
  const send=(op,id=crypto.randomUUID(),fields={})=>bridge.postMessage({op:'profile.'+op,id,...fields})
  const reading=$('reading').textContent
  let pending, edit, confirmSample, operation='enroll', active=false
  $('peopleRow').hidden=false
  initMeetings(send)
  const selected=new Set(), defaults=new Set()
  let customized=false
  function setDefaults(keys) {
    defaults.clear()
    for (const key of keys) defaults.add(key.toLowerCase())
    if (!customized && !active) {
      selected.clear()
      for (const key of defaults) selected.add(key)
      $('match').checked=selected.size>0
      syncSelection()
    }
  }
  const matchLabel=document.querySelector('label[for="match"]'), matchText=matchLabel.textContent
  function syncSelection() {
    matchLabel.textContent=$('match').checked
      ? (selected.size ? '按名单匹配 · 已选 '+selected.size+' 人' : '按名单匹配 · 未选成员')
      : matchText
    $('sayName').disabled=!$('match').checked || !selected.size
    if ($('sayName').disabled) $('sayName').checked=false
    for (const input of $('members').querySelectorAll('input[data-voice]')) {
      input.hidden=!$('match').checked
      input.checked=selected.has(input.dataset.voice)
    }
  }
  $('match').onchange=()=>{
    customized=true
    selected.clear()
    if ($('match').checked && registered?.size===1) selected.add(registered.values().next().value)
    syncSelection()
  }
  $('notes').onchange=()=>{
    $('retain').disabled=!$('notes').checked
    if ($('retain').disabled) $('retain').checked=false
  }
  let legacy=false, hasLocal=false, registered, listing=0
  send('memoryDefaults').then(keys=>{
    if (!listing && Array.isArray(keys)) setDefaults(keys)
  }).catch(()=>{})
  send('access').then(result=>{
    hasLocal=result===true
    if (hasLocal) $('legacy').hidden=false
  }).catch(()=>{})
  function status(text='') {
    $('profileStatus').textContent=text
    $('profileStatus').hidden=!text
  }
  function show(id,title) {
    for (const name of ['roster','editMember','removeMember','importMember','memoryPanel']) $(name).hidden=name!==id
    $('peopleTitle').textContent=title
    status()
    if (!dialog.open) dialog.showModal()
  }
  function busy(yes) {
    for (const id of ['memberName','memberInfo','consent','dropSupplement','dropQuestion','record','confirmDelete','confirmImport','importConsent']) $(id).disabled=yes
    $('levelMeter').hidden=true
    $('record').textContent=operation==='edit'?'保存':yes?'正在准备':'开始录入'
  }
  function openEditor(profile,op='enroll') {
    edit=profile?.key
    operation=op
    const recording=op!=='edit', extra=op==='supplement'||op==='question'
    $('memberName').value=profile?.name??''
    $('memberName').readOnly=extra
    $('memberDetails').hidden=extra
    $('memberInfo').value=extra?'':profile?.intro??''
    $('dropSupplementLine').hidden=recording||!profile.hasSupplement
    $('dropSupplement').checked=false
    $('dropQuestionLine').hidden=recording||!profile.hasQuestion
    $('dropQuestion').checked=false
    $('consent').checked=false
    $('consent').required=recording
    $('consentLine').hidden=$('reading').hidden=!recording
    $('reading').textContent=op==='question'?'“小婷，今天晚上吃什么好？要是周末天气不错，我们去哪儿走走？”':reading
    busy(false)
    const titles={enroll:'登记声纹',edit:'编辑档案',supplement:profile?.hasSupplement?'更新补录声纹':'补录声纹',
      question:profile?.hasQuestion?'更新自然问句':'录入自然问句'}
    show('editMember',titles[op])
    $(extra?'consent':'memberName').focus()
  }
  async function list(unlock=false) {
    const roster=$('members'), seq=++listing
    roster.replaceChildren()
    show('roster',legacy?'本机档案':'VFS 声纹管理')
    for(const line of document.querySelectorAll('#roster .privacyLine')) line.hidden=legacy
    $('legacy').hidden=!hasLocal && !legacy
    $('legacy').textContent=legacy?'返回 VFS':'从本机导入'
    $('enroll').disabled=true
    $('unlockProfiles').hidden=true
    $('enroll').hidden=legacy
    $('match').disabled=true
    if (!legacy) registered=null
    const profiles=await send(legacy?(unlock?'unlock':'legacy'):'list').catch(()=>null)
    if (!dialog.open || active || seq!==listing) return
    if (profiles==='locked') {
      $('enroll').hidden=true
      $('unlockProfiles').hidden=false
      return
    }
    if (!Array.isArray(profiles)) return status(legacy?'本机档案不可用':'VFS 档案不可用')
    if (legacy && !profiles.length) {
      hasLocal=legacy=false
      return list()
    }
    if (!legacy) {
      setDefaults(profiles.filter(p=>p.autoMemory).map(p=>p.key))
      registered=new Set(profiles.map(p=>p.key.toLowerCase()))
      for (const key of selected) if (!registered.has(key)) selected.delete(key)
      $('match').disabled=!profiles.length
      if (!selected.size) $('match').checked=false
    }
    $('profiles').textContent='声纹管理'
    for (const profile of profiles) {
      const row=document.createElement('div'), name=document.createElement('strong')
      name.textContent=profile.name
      if (!legacy) {
        const include=document.createElement('input')
        include.type='checkbox'
        include.dataset.voice=profile.key.toLowerCase()
        include.setAttribute('aria-label','本次匹配 · '+profile.name)
        include.onchange=()=>{
          customized=true
          if (include.checked) selected.add(include.dataset.voice)
          else selected.delete(include.dataset.voice)
          syncSelection()
        }
        name.prepend(include)
      }
      row.append(name)
      if (legacy) {
        const submit=document.createElement('button')
        const imported=registered?.has(profile.key.toLowerCase())
        submit.disabled=!registered || imported || registered.size>=14
        submit.textContent=!registered?'VFS 暂不可用':imported?'已导入':'导入 VFS'
        submit.onclick=()=>{
          edit=profile.key
          $('importConsent').checked=false
          $('importName').textContent=profile.name
          show('importMember','导入声纹')
        }
        row.append(submit)
      } else for (const [op,label] of [['supplement',profile.hasSupplement?'更新补录':'补录'],
          ['question',profile.hasQuestion?'更新问句':'自然问句'],['edit','编辑'],['memory',profile.autoMemory?'记忆已开':'记忆']]) {
        const button=document.createElement('button')
        button.textContent=label
        button.setAttribute('aria-label',label+' · '+profile.name)
        button.onclick=()=>op==='memory'?memoryPanel(profile):openEditor(profile,op)
        row.append(button)
      }
      const remove=document.createElement('button')
      remove.textContent=legacy?'删除本机原件':'删除'
      remove.setAttribute('aria-label','删除 · '+profile.name)
      remove.className='remove'
      remove.onclick=()=>{
        edit=profile.key
        $('deleteName').textContent=profile.name
        $('confirmDelete').textContent=legacy?'删除本机原件':'删除 VFS 声纹与档案'
        show('removeMember',legacy?'删除本机原件':'删除 VFS 声纹')
      }
      row.append(remove)
      roster.append(row)
    }
    syncSelection()
    $('enroll').disabled=legacy||profiles.length>=14
  }
  async function memoryPanel(profile,op='memories',fields={}) {
    const seq=++listing, key=profile.key.toLowerCase(), toggle=$('autoMemory'), rows=$('memoryRows')
    show('memoryPanel','个人记忆 · '+profile.name)
    toggle.disabled=$('memoryBack').disabled=true
    if (op==='memories') toggle.checked=profile.autoMemory===true
    rows.replaceChildren()
    $('peopleDone').disabled=op!=='memories'
    const result=await send(op,undefined,{key,...fields}).catch(()=>null)
    $('peopleDone').disabled=false
    if (!dialog.open || seq!==listing) return
    $('memoryBack').disabled=false
    if (!result || typeof result!=='object') {
      toggle.checked=profile.autoMemory===true
      return status('记忆服务不可用')
    }
    if (op==='memory') {
      profile.autoMemory=fields.consent
      if (fields.consent) { defaults.add(key);selected.add(key) }
      else { defaults.delete(key);selected.delete(key) }
      $('match').checked=selected.size>0
      syncSelection()
    }
    if (op!=='memories') return memoryPanel(profile)
    toggle.checked=result.enabled
    toggle.disabled=false
    toggle.onchange=()=>memoryPanel(profile,'memory',{consent:toggle.checked})
    for (const item of result.memories??[]) {
      const line=document.createElement('div'), remove=document.createElement('button')
      remove.textContent='忘记'
      remove.onclick=()=>memoryPanel(profile,'forget',{item:item.id})
      line.append(item.text,remove)
      rows.append(line)
    }
    if (!rows.childElementCount) status('暂无记忆')
  }
  $('memoryBack').onclick=()=>list()
  $('profiles').onclick=()=>{ if(!active){ legacy=false; list() } }
  $('legacy').onclick=()=>{legacy=!legacy;list()}
  $('unlockProfiles').onclick=()=>list(true)
  $('enroll').onclick=()=>openEditor()
  dialog.oncancel=event=>{ if ($('peopleDone').disabled) event.preventDefault() }
  $('peopleDone').onclick=()=>dialog.close()
  dialog.onclose=()=>{
    if(!selected.size) $('match').checked=false
    syncSelection()
    confirmSample?.(false)
    confirmSample=null
    if(pending) send('cancel',pending).catch(()=>{})
    pending=edit=null
    operation='enroll'
    $('editMember').reset()
    $('members').replaceChildren()
    $('memoryRows').replaceChildren()
    $('autoMemory').onchange=null
    $('peopleTitle').textContent='声纹管理'
    $('deleteName').textContent=''
    $('importName').textContent=''
    $('importMember').reset()
    busy(false)
  }
  globalThis.__confirmSample=id=>{
    if (id!==pending || !dialog.open) return false
    $('record').disabled=false
    $('record').textContent='说完了，保存'
    $('levelMeter').value=100
    return new Promise(resolve=>{confirmSample=resolve})
  }
  globalThis.__enrollProgress=(id,percent,more)=>{
    if (id!==pending || confirmSample) return
    const verb=operation==='question'?'提问':'朗读'
    const enough=operation==='question'?'有效语音已足':'录入即将完成'
    $('record').textContent=more?'请继续'+verb:percent===0?'请开始'+verb:percent===100?enough:'正在录入'
    $('levelMeter').value=percent
    $('levelMeter').hidden=false
  }
  async function perform(op,fields) {
    if(active || pending) return
    const id=pending=crypto.randomUUID()
    busy(true)
    status()
    const result=await send(op,id,fields).catch(()=>null)
    if(pending!==id) return
    pending=null
    busy(false)
    if(result==='closed') return
    if(result!==true) {
      const errors={
        noVoice:'未检测到人声，请检查麦克风',tooShort:'有效语音不足，请放慢语速重读',
        mixed:'可能有多人声音，请单独朗读',inconsistent:'前后声音不一致，请匀速重读',
        captureInterrupted:'收音中断，请重试',overloaded:'麦克风过载，请稍远些重试',
        modelUnavailable:'本机声纹模型不可用',retry:'未完成，请重试',locked:'本机档案不可用',
        localStore:'本机档案不可用',service:'VFS 档案操作失败',denied:'麦克风未授权',unavailable:'麦克风不可用'
      }
      if(op==='question') Object.assign(errors,{tooShort:'有效语音不足，请再试一次',
        mixed:'可能有多人声音，请单独提问',inconsistent:'前后声音不一致，请重试'})
      return status(errors[result]??'未完成')
    }
    if(op==='import'){legacy=false;$('importMember').reset()}
    $('editMember').reset()
    await list()
    status(({import:'已导入 VFS',removeLocal:'已删除本机原件',enroll:'已登记',supplement:'已补录',question:'已录入自然问句',edit:'已保存',delete:'已删除'})[op])
  }
  $('confirmDelete').onclick=()=>perform(legacy?'removeLocal':'delete',{key:edit})
  $('importMember').onsubmit=e=>{
    e.preventDefault()
    if (legacy && $('importConsent').checked) perform('import',{key:edit,consent:true})
  }
  $('editMember').onsubmit=e=>{
    e.preventDefault()
    if(confirmSample) {
      $('record').disabled=true
      $('record').textContent='保存中'
      confirmSample(true)
      confirmSample=null
      return
    }
    const name=$('memberName').value.trim()
    if(!name) return $('memberName').focus()
    if(operation!=='edit' && !$('consent').checked) return
    if(operation==='supplement'||operation==='question') return perform(operation,{key:edit,consent:true})
    perform(operation,{key:edit??'',name,intro:$('memberInfo').value.trim(),
      consent:$('consent').checked,dropSupplement:$('dropSupplement').checked,dropQuestion:$('dropQuestion').checked})
  }
  return {
    begin() {
      active=true
      $('peopleRow').hidden=true
      const match=$('match').checked && selected.size>0, temporary=$('guests').checked
      const context=$('notes').checked, history=context && $('retain').checked
      return {match,selection:match?[...selected]:[],useMemory:match&&[...selected].some(k=>defaults.has(k)),onlineName:match && $('sayName').checked,
        temporary,context,history,requestedHistory:history,segments:match||temporary}
    },
    end(options) {
      active=false
      customized=false
      for (const id of ['match','sayName','guests','notes','retain']) $(id).checked=false
      setDefaults([...defaults])
      $('retain').disabled=true
      $('withdraw').hidden=true
      $('profiles').textContent='声纹管理'
      $('peopleRow').hidden=false
    }
  }
}

// Session grants stay in the native host. The view receives display fields
// and a random record key only. Never cache content in web storage.
function initMeetings(send) {
  const $=id=>document.getElementById(id), dialog=$('meetings')
  const rows=$('meetingRows'), more=$('meetingMore'), status=$('meetingStatus')
  const stamp=ms=>new Date(ms).toLocaleString('zh-CN',{month:'numeric',day:'numeric',hour:'2-digit',minute:'2-digit'})
  let current, timer, seq=0
  function clear() {
    seq++
    clearTimeout(timer)
    rows.replaceChildren()
    rows.scrollTop=0
    more.hidden=$('meetingChoices').hidden=true
    more.onclick=null
    status.textContent=''
    current=null
  }
  function detail(entry,number) {
    const line=document.createElement('div'), who=document.createElement('strong'), text=document.createElement('p')
    const tag=entry.speaker==='assistant'?'小婷':entry.speaker==='unknown'?'未归属':'发言人 '+entry.speaker
    who.textContent=number+' · '+tag+' · '+new Date(entry.at_ms).toLocaleTimeString('zh-CN')+
      (entry.revises?' · 更正第 '+entry.revises+' 条':'')
    text.textContent=entry.text
    line.append(who,text)
    rows.append(line)
  }
  function item(info) {
    const button=document.createElement('button'), when=document.createElement('strong'), count=document.createElement('small')
    when.textContent=stamp(info.start_ms)+' · '+info.count+' 条'+(info.partial?' · 记录不全':'')
    count.textContent=stamp(info.expires_ms)+' 到期'
    button.append(when,count)
    button.onclick=()=>openPage(info)
    rows.append(button)
  }
  async function page(offset=0) {
    const n=++seq, selected=current
    more.hidden=true
    const result=await send(selected?'historyRead':'historyList',undefined,
      {key:selected?.id??'',offset}).catch(()=>null)
    if (n!==seq || !dialog.open) return
    if (!result || typeof result!=='object') { clear();status.textContent='记录已过期或不可用';return }
    if (selected) {
      if (Date.now()>=selected.expires_ms) return openPage()
      if (selected.partial) status.textContent='记录不全'
      for (const [i,e] of (result.entries??[]).entries()) detail(e,offset+i+1)
      $('meetingChoices').hidden=false
    } else {
      for (const h of result.meetings??[]) if (h.expires_ms>Date.now()) item(h)
      status.textContent=rows.childElementCount?'近 3 天':'暂无记录'
    }
    if (result.next>offset) {
      more.hidden=false
      more.onclick=()=>page(result.next)
    }
  }
  function openPage(info) {
    clear()
    current=info
    $('meetingTitle').textContent=info?stamp(info.start_ms):'讨论记录'
    $('meetingBack').hidden=!info
    $('meetingKeep').hidden=true
    $('meetingDelete').disabled=false
    $('meetingDelete').textContent='删除本场记录'
    if (info) {
      status.textContent=stamp(info.expires_ms)+' 到期'
      timer=setTimeout(()=>openPage(),Math.max(0,info.expires_ms-Date.now()))
    }
    page()
  }
  $('pastMeetings').onclick=()=>{dialog.showModal();openPage()}
  $('meetingBack').onclick=()=>openPage()
  $('meetingClose').onclick=()=>dialog.close()
  $('meetingKeep').onclick=()=>{
    $('meetingDelete').textContent='删除本场记录'
    $('meetingKeep').hidden=true
  }
  $('meetingDelete').onclick=async()=>{
    if (!current) return
    if ($('meetingKeep').hidden) {
      $('meetingKeep').hidden=false
      $('meetingDelete').textContent='确认删除'
      return
    }
    const n=++seq
    $('meetingDelete').disabled=true
    const result=await send('historyRemove',undefined,{key:current.id}).catch(()=>null)
    if (n!==seq || !dialog.open) return
    if (!result || typeof result!=='object') {
      status.textContent='删除失败'
      $('meetingDelete').disabled=false
    } else openPage()
  }
  dialog.onclose=()=>{
    clear()
    $('meetingTitle').textContent='讨论记录'
    send('historyClose').catch(()=>{})
  }
}
