// Status belongs to the service, including while the user is on the idle screen.
export function watchService(icon) {
  let timer, pending, failures=0
  function set(state, label) {
    if (icon.dataset.state===state) return
    icon.dataset.state=state
    icon.setAttribute('aria-label',label)
  }
  async function check() {
    clearTimeout(timer)
    if (pending || document.hidden) return
    const controller=pending=new AbortController()
    const timeout=setTimeout(()=>controller.abort(),5000)
    let ok=false
    try {
      const response=await fetch('/ready',{signal:controller.signal,cache:'no-store',redirect:'error'})
      ok=response.ok && (await response.json()).ready===true
    } catch { /* Treat a timeout like a negative probe. */ }
    clearTimeout(timeout)
    if (pending!==controller) return
    pending=null
    failures=ok?0:failures+1
    if (ok) set('ready','语音服务可用')
    else if (icon.dataset.state!=='ready' || failures>=2) set('unavailable','语音服务不可用')
    timer=setTimeout(check,ok?15000:6000)
  }
  document.addEventListener('visibilitychange',()=>{
    if (document.hidden) {
      clearTimeout(timer)
      pending?.abort()
      pending=null
      set('checking','正在检查服务')
    } else check()
  })
  check()
}
