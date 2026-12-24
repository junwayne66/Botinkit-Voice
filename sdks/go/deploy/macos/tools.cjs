'use strict'
// The relay starts one sidecar per call. Its only input is a typed tool request.
// No transcript, credentials, user profile, login cookies or arbitrary paths.
const fs = require('node:fs')
const path = require('node:path')
const {createRequire} = require('node:module')
const {createInterface} = require('node:readline')
const {tmpdir} = require('node:os')
const config = require('./runtime.json')
const pinned = createRequire(path.join(config.modules, '..', 'package.json'))
const {Client} = pinned('@modelcontextprotocol/sdk/client/index.js')
const {StdioClientTransport} = pinned('@modelcontextprotocol/sdk/client/stdio.js')
const {InMemoryTransport} = pinned('@modelcontextprotocol/sdk/inMemory.js')
const root = path.join(__dirname, 'library')
const bookmarks = require('./bookmarks.json')
const files = fs.readdirSync(root, {withFileTypes:true}).filter(d=>d.isFile() && /\.(txt|csv|md)$/.test(d.name)).map(d=>d.name)
const directory = fs.mkdtempSync(path.join(tmpdir(), 'voice-tools-'))
const send = obj => process.stdout.write(JSON.stringify(obj)+'\n')
const clients = []
const servers = []
let browser, stage
const capabilities = {}

async function connect(transport, allowed) {
  const c = new Client({name:'botinkit-voice', version:'1.0'})
  clients.push(c)
  await c.connect(transport)
  const available = new Set()
  let cursor
  do {
    const result = await c.listTools(cursor ? {cursor} : undefined)
    for (const tool of result.tools) available.add(tool.name)
    cursor = result.nextCursor
  } while (cursor)
  for (const name of allowed) {
    if (!available.has(name)) throw Error('missing MCP tool')
  }
  return async (name,args) => {
    if (!allowed.includes(name)) throw Error('tool unavailable')
    // First navigation includes a cold, sandboxed Chrome launch. Leave
    // room for focus, snapshot and query checks in the relay's 15 s budget.
    const timeout=name==='browser_navigate'?11000:2000
    const result = await c.callTool({name,arguments:args},undefined,{timeout})
    if (result.isError) throw Error(/timeout|timed out/i.test(JSON.stringify(result.content))?'timeout':'tool failed')
    return result.content.filter(x=>x.type==='text').map(x=>x.text).join('\n')
  }
}

async function filesystem(){
  const call = await connect(new StdioClientTransport({
    command:process.execPath, args:[path.join(config.modules,'@modelcontextprotocol/server-filesystem/dist/index.js'),root],
    cwd:directory, env:{HOME:directory,PATH:'/usr/bin:/bin'}, stderr:'ignore'
  }),['list_directory','read_text_file'])
  capabilities.list_directory = async () => {
    const list = await call('list_directory',{path:root})
    return files.filter(file=>list.includes(file)).join('\n')
  }
  capabilities.read_text_file = async ({path:file}) => {
    if (!files.includes(file)) throw Error('outside library')
    const target=path.join(root,file)
    if (!fs.lstatSync(target).isFile()) throw Error('not a bundled file')
    return call('read_text_file',{path:target})
  }
}

async function webReader(google) {
  let context,current,loaded,verification
  const matches=u=>u.href===current.href || (current.searchParams.has('q') && u.origin===current.origin &&
    u.pathname===current.pathname && u.searchParams.get('q')===current.searchParams.get('q'))
  async function pageContext(){
    if (context?.browser()?.isConnected()) return context
    stage='launch'
    if (!browser?.isConnected()) {
      const {chromium}=pinned('playwright')
      browser=await chromium.launch({executablePath:config.chrome,headless:config.headless===true,
        chromiumSandbox:true,timeout:6000,args:['--no-first-run','--disable-sync','--disable-background-networking']})
    }
    // Google renders results with scripts. Never enable them in the bookmark context.
    context=await browser.newContext({locale:'zh-CN',acceptDownloads:false,javaScriptEnabled:google,serviceWorkers:'block'})
    const active=context
    context.once('close',()=>{if(context===active) context=undefined})
    context.on('response',res=>{
      if (context!==active || res.request().resourceType()!=='document' || !matches(new URL(res.url()))) return
      loaded=res.ok()
      if (res.status()===429 || (google && res.headers().location?.includes('/sorry/'))) verification=true
    })
    await context.route('**/*',route=>{
      const req=route.request()
      const u=new URL(req.url())
      const type=req.resourceType()
      if (google && type==='document' && u.origin===current.origin && u.pathname.startsWith('/sorry/')) verification=true
      const allowed=u.origin===current.origin && req.method()==='GET' &&
        (type==='document' ? matches(u) && !req.frame().parentFrame() :
          ['image','stylesheet','font'].includes(type) || google && type==='script')
      return allowed ? route.continue() : route.abort()
    })
    stage='navigation'
    return context
  }
  const {createConnection}=pinned('@playwright/mcp')
  const [local,remote]=InMemoryTransport.createLinkedPair()
  const server=await createConnection({outputDir:directory,webmcp:false,saveSession:false,snapshot:{mode:'none'},
    timeouts:{action:4000,navigation:4800}},pageContext)
  servers.push(server)
  await server.connect(remote)
  const call=await connect(local,['browser_navigate','browser_snapshot'])
  return async (url,query)=>{
    current=url
    loaded=verification=false
    stage='navigation'
    try {
      await call('browser_navigate',{url:current.href})
    } finally {
      if (verification) stage='verification'
    }
    const page=context?.pages().find(p=>matches(new URL(p.url())))
    if (verification || !loaded || !page || page.isClosed()) throw Error('page unavailable')
    if (!config.headless) {
      stage='focus'
      // A stalled window must not block the next call on the serial RPC stream.
      let timer
      try {
        await Promise.race([page.bringToFront(),
          new Promise((_,reject)=>{timer=setTimeout(()=>reject(Error('focus timeout')),650)})])
      } finally { clearTimeout(timer) }
    }
    stage='snapshot'
    const snapshot=await call('browser_snapshot',{})
    if (!snapshot || snapshot.includes('chrome-error://')) throw Error('no page')
    if (query) {
      stage='results'
      const box=page.locator('input[name=q],textarea[name=q]').first()
      if (!matches(new URL(page.url())) || await box.inputValue({timeout:900})!==query) throw Error('wrong query')
      // Pass just the visible result titles. No arbitrary links or page instructions.
      const results=page.locator(google?'#search a h3:visible':'#main .res-title:visible')
      const titles=(await results.allInnerTexts()).map(t=>t.trim()).filter(Boolean).slice(0,5)
      if (!titles.length) throw Error('no results')
      return JSON.stringify({titles:titles.map(t=>t.slice(0,160))})
    }
    return snapshot.replace(/ \[ref=[^\]]+\]/g,'').replace(/^\s*-\s*(generic|listitem|paragraph|text):?\s*/gm,' ').trim()
  }
}

async function pages(){
  if (!config.chrome || !fs.existsSync(config.chrome)) return
  const read=await webReader(false)
  capabilities.browser_navigate=async ({url})=>{
    if (!Object.values(bookmarks).includes(url)) throw Error('not bookmarked')
    return read(new URL(url))
  }
  const google=await webReader(true)
  // browser_search is a host action over the two discovered Playwright MCP tools.
  capabilities.browser_search=async args=>{
    const {engine,query}=args
    if (Object.keys(args).length!==2 || !['google','360'].includes(engine) ||
        typeof query!=='string' || !query || query!==query.trim() || [...query].length>160 ||
        /[\r\n\0]/.test(query)) throw Error('invalid search')
    const url=new URL(engine==='google'?'https://www.google.com/search':'https://www.so.com/s')
    url.searchParams.set('q',query)
    return (engine==='google'?google:read)(url,query)
  }
}

async function main(){
  await Promise.allSettled([filesystem(),pages()])
  send({names:Object.keys(capabilities),files:capabilities.read_text_file?files:[],pages:capabilities.browser_navigate?bookmarks:{}})
  const lines=createInterface({input:process.stdin,crlfDelay:Infinity})
  for await (const line of lines){
    stage=undefined
    try{
      const {name,args}=JSON.parse(line)
      if (!Object.hasOwn(capabilities,name)) throw Error('unknown capability')
      const text=await capabilities[name](args)
      if (!text?.trim()) throw Error('empty output')
      send({ok:true,text:text.slice(0,7500)})
    } catch (err) {
      // Neither a browser exception nor a page URL belongs in call logs.
      const failure=stage ? {stage,timeout:/timeout|timed out/i.test(err.message)} : {}
      send({ok:false,...failure})
    }
  }
}

async function close(){
  await Promise.allSettled(clients.map(c=>c.close()))
  await Promise.allSettled(servers.map(s=>s.close()))
  await browser?.close().catch(()=>{})
  fs.rmSync(directory,{recursive:true,force:true})
}
main().catch(()=>{process.exitCode=1}).finally(close)
