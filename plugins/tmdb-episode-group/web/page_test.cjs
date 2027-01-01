// Run with Node.js 20+ using only built-in modules. HTTP and DOM are simulated.
const fs=require('node:fs'),vm=require('node:vm'),assert=require('node:assert/strict');
const html=fs.readFileSync(__dirname+'/page.html','utf8');
const all=n=>[n,...n.children.flatMap(all)];
const cards=root=>all(root).filter(e=>e.tag==='article');
class El {
 get parentElement(){return this.parent||this}
 focus(){}
 constructor(tag){this.tag=tag;this.children=[];this.style={};this.classList={
   add:k=>this.classList.toggle(k,true),toggle:(k,on)=>{
     const names=new Set((this.className||'').split(' ').filter(Boolean));
     if(on)names.add(k);else names.delete(k);
     this.className=[...names].join(' ');
   }
 };this.dataset={};this.open=false;}
 setAttribute(k,v){this[k]=v}
 addEventListener(k,f){this['on'+k]=f}
 prepend(n){this.children.unshift(n);n.parent=this}
 append(...nodes){this.children.push(...nodes);nodes.forEach(n=>n.parent=this)}
 replaceWith(n){const a=this.parent.children;a[a.indexOf(this)]=n;n.parent=this.parent}
 remove(){this.parent.children=this.parent.children.filter(x=>x!==this)}
 replaceChildren(...nodes){this.children=[];this.append(...nodes)}
 querySelector(sel){return all(this).find(e=>e.className?.split(' ').includes(sel.slice(1)))}
 closest(sel){
   for(let node=this;node;node=node.parent){
     if(sel.split(',').some(x=>x===node.tag||node.className?.split(' ').includes(x.slice(1))))return node;
   }
 }
 showModal(){this.open=true}
 close(){this.open=false}
}
function setup(source,fetch){
 const ids=Object.fromEntries(Array.from(source.matchAll(/id="([^"]+)"/g),m=>[m[1],new El(m[1])]));
 ids.actionDialog.tag='dialog';
 // Bars move with the document at every breakpoint. Only the dialog body scrolls.
 const css=source.split('<style>')[1].split('</style>')[0]
 for(const bar of ['topbar','batchbar','choice-bar']){
   assert(css.includes('.'+bar+'{position:static;'))
 }
 assert.doesNotMatch(css,/position\s*:\s*(?:-webkit-)?(?:sticky|fixed)\b/i)
 assert.match(css,/dialog\[open\]\{[^}]*flex-direction:column[^}]*overflow:hidden/)
 assert.match(css,/dialog>\.dialog-body\{[^}]*overflow:auto/)
 assert.equal((source.match(/<nav\b/g)||[]).length,1)
 assert.match(source,/<header class="topbar panel">[\s\S]*class="tabs"[\s\S]*class="theme"[\s\S]*id="btnDetect"[\s\S]*<\/header>/)
 assert.match(source,/\.tabs\{[^}]*overflow-x:auto/)
 assert.match(source,/:root\{[^}]*--bg:#f5f3ff[^}]*--paper:#fff/)
 assert.match(source,/:root\[data-theme=dark\]\{[^}]*--bg:#19172f[^}]*--paper:#23233b/)
 assert.match(source,/id="overview"[\s\S]*id="metrics"[\s\S]*<\/section>\s*<section id="library"[^>]*hidden>/)
 assert.equal((source.match(/id="metrics"/g)||[]).length,1)
 assert.doesNotMatch(source.slice(source.indexOf('<section id="library"'),source.indexOf('</main>')),/metrics|class="stat/)
 assert.doesNotMatch(source,/<script[^>]+src=|<link[^>]+href=|<img\b|@import/)
 assert.doesNotMatch(source,/cache-days|cacheDays|cache-period|daySwitch|pickedDays|chooseDays/)
 assert.doesNotMatch(source,/采用并写回|仅采用|保存指定|已配置/)
 assert.match(source,/#btnDetect,#quick \.btn\.primary,\.card \.btn\.primary\{background:var\(--tint\);color:var\(--accent\)[^}]*box-shadow:none/)
 assert.match(source,/#btnDetect:hover,#quick \.btn\.primary:hover,\.card \.btn\.primary:hover\{[^}]*filter:none/)
 assert.match(source,/:root\{[^}]*--warn:#806c46;--warnbg:#fff7e3/)
 assert.match(source,/\.season-line span\.diff\{color:var\(--warn\);background:var\(--warnbg\);font-weight:500;/)
 assert.match(source,/#quick\{[^}]*width:min\(100%,296px\)/)
 const tabs=new El('nav');
 const themes=Array.from(source.matchAll(/<button data-theme="([^"]+)"/g),m=>Object.assign(new El('button'),{dataset:{theme:m[1]}}));
 const document={documentElement:new El('html'),createElement:t=>new El(t),createElementNS:(_,t)=>new El(t),
   createTextNode:t=>Object.assign(new El('text'),{textContent:t}),getElementById:id=>ids[id],
   addEventListener(){},querySelector:s=>s==='.tabs'?tabs:new El('div'),querySelectorAll:s=>s==='.theme button'?themes:[],
   cookie:'nova_csrf=old; nova_csrf_12345678=inst'};
 const values=new Map();
 const localStorage={getItem:k=>values.get(k),setItem:(k,v)=>values.set(k,v)};
 const system={matches:false,addEventListener(k,f){this[k]=f}};
 const ctx=vm.createContext({document,URL,URLSearchParams,Headers,Response,fetch,location:{origin:'https://example.org'},
   AbortController,setTimeout,clearTimeout,localStorage,matchMedia:()=>system});
 return {ctx,ids,tabs,themes,values,system,init:()=>vm.runInContext(source.split('<script>')[1].split('</script>')[0],ctx)};
}
const group='5eb730dfca7ec6001f7beb51';
const series={seriesId:'s',tv:71446,name:'<纸房子>',class:'needs',mode:'open',decision:{localCounts:{1:13},state:'ambiguous',groups:Array.from({length:6},(_,i)=>({name:'组'+i,id:group,counts:{1:13},exact:true}))}};
const post=[],get=[],queries=[];
function checkNav(tabs){
 assert.deepEqual(tabs.children.map(b=>b.children[1].textContent),['总览','需要剧集组','已映射','结构不一致','已忽略','全部剧集'])
 assert(tabs.children.every(b=>b.children.length===2 && b.children[0].tag==='svg' && b.children[1].tag==='span'))
}
const counts=ids=>ids.metrics.children.map(b=>b.children[1].textContent);
const responses={
  status:{configured:{tmdb:true,server:true,host:true},counts:{needs:1,suspicious:2,configured:7,ignored:2,aligned:790,total:813}},
  series:{total:1,items:[series]},
  preview:{
    seriesId:'s',expiresAt:Math.floor(Date.now()/1000)+900,previewId:'p',groupId:group,groupName:'Parts',writeMode:'fill',writeStills:false,total:1,
    entries:[{season:1,number:1,status:'ok',targetName:'New',targetId:123,localName:'Old',replaceFields:['Name'],fillFields:[]}]
  },
  assign:{mode:'manual'},apply:{id:'job',kind:'apply'},
  'jobs/job':{
    state:'done',kind:'apply',message:'已完成',total:1,checked:1,ok:1,skipped:0,failed:0,
    imagesTotal:1,imagesOk:0,imagesFailed:1,
    results:[{status:'ok',message:'S01E01 已更新',imageStatus:'failed',imageMessage:'宿主返回 HTTP 500'}]
  },
  ignore:{ignored:true},unassign:{mode:'disabled'}
};
const fetch=async(url,opts)=>{
 const route=url.pathname.slice('/api/tvgroup/'.length);
 if(opts.method==='POST'){
 assert.equal(opts.headers.get('X-Nova-CSRF'),'inst');post.push([route,JSON.parse(opts.body)]);
  }else{
   get.push(route)
   if(route==='series')queries.push(url.searchParams.get('filter'))
 }
 if(responses[route] instanceof Error)throw responses[route];
 if(!responses[route])throw Error(route);
 return new Response(JSON.stringify(responses[route]),{headers:{'content-type':'application/json','X-Nova-CSRF-Cookie':'nova_csrf_12345678'}})
};
const {ctx,ids,tabs,themes,values,system,init}=setup(html,fetch);
const flush=()=>new Promise(resolve=>setImmediate(resolve));
const has=(el,text)=>all(el).some(n=>n.textContent===text);
const btn=(n,text)=>all(n).find(e=>e.tag==='button'&&e.textContent===text);
function pick(root,index=0){
 const radio=all(root).filter(e=>e.type==='radio')[index]
 assert(radio&&!radio.disabled)
 radio.checked=true
 radio.onchange()
}
async function run(){
 await init()
 assert(Buffer.byteLength(html)<100000 && !html.includes('innerHTML'))
 assert.equal(tabs.children.length,6)
 const config=JSON.parse(fs.readFileSync(__dirname+'/../manifest.json','utf8')).config
 const cache=config.find(c=>c.key==='cacheDays')
 assert.equal(cache.type,'select')
 assert.deepEqual(cache.options.map(o=>o.value),['1','3','7'])
 assert.deepEqual(config.find(c=>c.key==='language').options.map(o=>o.value),['zh-CN','zh-TW','en-US'])
 assert.equal(cache.default,'3')
 assert.deepEqual(cache.options.map(o=>o.label),['1 天','3 天','7 天'])
 assert(!config.some(c=>['batchLimit','tmdbConcurrency','cacheHours'].includes(c.key)))
 assert.deepEqual([...vm.runInContext('Object.keys(modes)',ctx)],['incremental','full','force'])
 assert.equal(ids.scanMenu.children.length,3)
 ctx.statusWarning({...responses.status,upgrade:{pending:2,review:1,ignored:1}})
 assert(ids.warn.hidden&&!ids.upgrade.hidden&&!ids.upgrade.open)
 assert.deepEqual(ids.upgrade.children.map(e=>e.textContent.split('。')[0]),['3 部剧暂停自动补缺 · 查看恢复方法','2 部待核对','1 部需手动复核','1 部已忽略'])
 ids.upgrade.open=true
 ctx.statusWarning({...responses.status,upgrade:{ignored:1}})
 assert(ids.upgrade.open&&/已忽略/.test(ids.upgrade.children[0].textContent))
 ctx.statusWarning({...responses.status,upgrade:{}})
 assert(ids.upgrade.hidden&&!ids.upgrade.open)
 assert.doesNotMatch(html,/离线预览|演示逐集结果|demoTask|demoOrigin/)
 assert.deepEqual(get,['status'])
 assert.equal(ids.section.textContent,'总览')
 assert(!ids.overview.hidden && ids.library.hidden)
 checkNav(tabs)
 assert.deepEqual(ids.metrics.children.map(b=>b.children[0].textContent),['需要剧集组','已映射','结构不一致','已忽略'])
 assert.deepEqual(ids.quick.children.slice(1,4).map(b=>b.children[1].textContent),['查看需要剧集组','查看已映射','查看结构不一致'])
 assert.deepEqual(counts(ids),[1,7,2,2])
 assert.equal(ids.summary.textContent,'已扫描 813 部剧集，其中 790 部与主条目一致；需处理 12 部：已处理 9 部（已映射 7、已忽略 2），待处理 3 部（需要剧集组 1、结构不一致 2）。')
 assert.equal(ids.fraction.textContent,'已处理 9 / 12')
 assert.equal(ids.percent.textContent,'75%')
 assert.equal(ids.progressArc['stroke-dasharray'],'75 100')
 ctx.renderCounts({total:1,ignored:2,needs:1})
 assert.equal(ids.percent.textContent,'67%')
 assert.match(ids.summary.textContent,/其中 0 部与主条目一致/)
 ctx.renderCounts({total:9,configured:5,needs:0,suspicious:0})
 assert.equal(ids.percent.textContent,'100%')
 assert.equal(ids.fraction.textContent,'已处理 5 / 5')
 ctx.renderCounts({total:813,aligned:790})
 assert.match(ids.summary.textContent,/其中 790 部与主条目一致/)
 ctx.renderCounts({total:813,aligned:813})
 assert.equal(ids.percent.textContent,'100%')
 assert.equal(ids.fraction.textContent,'无需处理')
 assert.match(ids.summary.textContent,/全部与主条目一致/)
 ctx.renderCounts({total:0})
 assert.equal(ids.percent.textContent,'0%')
 assert.equal(ids.fraction.textContent,'尚未检测')
 assert.equal(ids.progressArc['stroke-dasharray'],'0 100')
 assert.equal(ids.progressArc['stroke-linecap'],'butt')
 ctx.renderCounts(responses.status.counts)
 assert.deepEqual(tabs.children.map(b=>b.dataset.f),['overview','needs','configured','suspicious','ignored','all'])
 const descriptions=new Set()
 for(const b of tabs.children){
   assert.equal(b.children[0].tag,'svg')
   const home=b.dataset.f==='overview'
   await b.onclick()
   assert.equal(ids.section.textContent,b.children[1].textContent)
   assert.equal(ids.overview.hidden,!home)
   assert.equal(ids.library.hidden,home)
   assert.deepEqual(tabs.children.filter(t=>t['aria-pressed']==='true'),[b])
   assert.deepEqual(tabs.children.filter(t=>t.className.includes('active')),[b])
   if(home)continue
   assert(ids.description.textContent)
   descriptions.add(ids.description.textContent)
 }
 assert.equal(descriptions.size,5)
 assert.deepEqual(queries,['needs','configured','suspicious','ignored','all'])
 for(const link of [...ids.metrics.children,...ids.quick.children.slice(1,4),ids.viewAll]){
   await tabs.children[0].onclick()
   assert.equal(ids.list.children.length,0)
   await link.onclick()
   assert(ids.overview.hidden&&!ids.library.hidden)
 }
 assert.deepEqual(queries.slice(5),['needs','configured','suspicious','ignored','needs','configured','suspicious','all'])
 assert.equal(ids.quick.children[0].onclick,ids.btnDetect.onclick)
 ctx.renderDetectState({detect:{running:true,checked:44,total:77}})
 assert(ids.btnDetect.disabled&&ids.quick.children[0].disabled&&!ids.scan.hidden)
 assert.equal(ids.scanProgress.value,44)
 assert.equal(ids.scanProgress.max,77)
 ctx.renderDetectState({detect:{finishedAt:1,checked:77}})
 assert(!ids.btnDetect.disabled&&!ids.quick.children[0].disabled&&ids.scan.hidden)
 assert.equal(ctx.document.documentElement.dataset.theme,'light')
 system.matches=true; system.change()
 assert.equal(ctx.document.documentElement.dataset.theme,'dark')
 themes[1].onclick()
 assert.equal(values.get('tmdb-episode-group.theme'),'light')
 assert.equal(ctx.document.documentElement.dataset.theme,'light')
 ctx.notice('old')
 await tabs.children[2].onclick()
 assert(ids.result.hidden && ids.result.textContent==='' && ids.section.textContent==='已映射')
 ctx.notice('old')
 ids.q.value='71446';ids.q.oninput()
 assert(ids.result.hidden)
 await new Promise(resolve=>setTimeout(resolve,320))
 assert.equal(vm.runInContext('S.q',ctx),'71446')
 ctx.notice('old')
 await ctx.loadList()
 assert(ids.result.hidden)
 ctx.renderDetectState({counts:{},detect:{finishedAt:1,error:'old failure'}})
 assert(!ids.detectInfo.textContent.includes('old failure'))
 assert.match(ids.detectInfo.textContent,/识别失败 · 已检查 0 部/)
 await tabs.children[1].onclick()
 const card=ids.list.children[0],dlg=ids.actionDialog;
 assert.equal(ids.metrics.children[3].children[1].textContent,2)
 const radios=all(card).filter(e=>e.type==='radio')
 assert.equal(radios.length,6)
 assert(radios.every(r=>!r.checked))
 const adopt=btn(card,'采用')
 const shared=card.querySelector('.choice-bar')
 assert(shared.hidden&&adopt.parent===shared)
 assert.deepEqual(all(shared).filter(e=>e.tag==='button'),[adopt])
 await adopt.onclick()
 assert.equal(post.length,0)
 pick(card,3)
 assert(!shared.hidden&&has(card,'已选 · 组3'))
 const code=card.querySelector('.code')
 code.value='manual';code.oninput()
 assert(has(card,'已选 · 手动指定')&&radios.every(r=>!r.checked))
 code.value='';code.oninput()
 assert(shared.hidden)
 pick(card)
 assert.equal(post.length,0)
 const saved=responses.preview
 responses.preview=Error('该剧集组数据异常')
 ctx.notice('old')
 await adopt.onclick()
 assert(ids.result.hidden && !dlg.open)
 assert.equal(card.querySelector('.msg').textContent,'该剧集组数据异常')
 responses.preview=saved;post.length=0
 ctx.notice('old')
 assert.equal(all(card).filter(e=>e.textContent==='采用').length,1)
 assert(!btn(card,'自动匹配并保存'))
 await adopt.onclick()
 assert(dlg.open)
 assert.equal(post.length,1)
 assert(ids.result.hidden && !card.querySelector('.msg').textContent)
 assert(!dlg.querySelector('.options')&&!btn(dlg,'确认写回'))
 await btn(dlg,'确认采用').onclick()
 assert.deepEqual(post,[['preview',{seriesId:'s',groupId:group}],['assign',{seriesId:'s',groupId:group,previewId:'p'}]])
 assert(!dlg.open && !ids.tasks.children.length && !get.includes('jobs/job'))
 assert.equal(ids.section.textContent,'需要剧集组')
 assert(!ids.result.hidden&&ids.result.role==='status'&&ids.result.textContent.includes('已映射'))
 const mapped={...series,mode:'manual',groupId:group,rev:3}
 responses.series.items=[mapped]
 await tabs.children[5].onclick()
 assert(!btn(ids.list,'预览写回') && !ids.list.querySelector('.mapping-info') && ids.result.hidden)
 await tabs.children[2].onclick()
 assert.equal(post.length,2)
 const details=ids.list.querySelector('.metadata')
 assert(details&&!details.open)
 post.length=0
 responses.preview={...saved,revision:3,entries:[
   {season:0,number:1,status:'special',note:'特别篇或未知集号'},
   {...saved.entries[0],currentTmdb:'567',targetAirDate:'2020-02-03',targetOverview:'<b>简介</b>',stillUrl:'mock',versions:2},
   {season:1,number:2,status:'locked',note:'条目已锁定',targetId:124},
   {season:2,number:101,status:'conflict',note:'位置缺失'}
 ]}
 details.open=true;await details.ontoggle()
 const seasons=details.querySelector('.seasons').children
 assert.deepEqual(seasons.map(b=>b.textContent),['特别篇 / 未知季 · 1 集','第 1 季 · 2 集','第 2 季 · 1 集'])
 assert.equal(seasons[1]['aria-pressed'],'true')
 for(const text of ['S01E01','New','2020-02-03','<b>简介</b>','条目已锁定','TMDB 暂无分集简介'])assert(has(details,text))
 const facts=details.querySelector('.facts')
 assert(facts.children[0].textContent.includes('Old')&&facts.children[0].textContent.includes('567'))
 assert(facts.children[1].textContent.includes('123')&&facts.children[1].textContent.includes('有剧照'))
 seasons[2].onclick()
 assert(has(details,'S02E101')&&has(details,'位置缺失')&&!has(details,'S01E01'))
 seasons[0].onclick()
 assert(has(details,'S00E01')&&has(details,'特别篇或未知集号'))
 assert.deepEqual(post,[['preview',{seriesId:'s',groupId:group}]])
 assert(!dlg.open&&!ids.tasks.children.length)
 details.open=false;await details.ontoggle()
 assert(!details.querySelector('.seasons'))
 responses.preview.revision=4
 details.open=true;await details.ontoggle()
 assert(details.querySelector('.err').textContent.includes('映射已变化'))
 responses.preview=Error('读取失败')
 await details.ontoggle()
 assert(details.querySelector('.err').textContent.includes('读取失败'))
 responses.preview={...saved,revision:3,entries:[]}
 await details.ontoggle()
 assert(has(details,'暂无本地分集。'))
 const loading=details.ontoggle()
 details.open=false;await details.ontoggle();await loading
 assert(!details.querySelector('.seasons')&&!has(details,'暂无本地分集。'))
 assert(post.every(([path])=>path==='preview'))
 post.length=0
 responses.preview={...saved,revision:3,previewId:'p2',writeMode:'replace',writeStills:true}
 await btn(ids.list,'预览写回').onclick()
 assert(dlg.open && dlg.querySelector('.options') && !btn(dlg,'确认采用'))
 assert.equal(dlg.querySelector('.dialog-body'),dlg.children[1])
 assert.equal(dlg.querySelector('.acts').parent,dlg)
 assert.deepEqual(post,[['preview',{seriesId:'s',groupId:group}]])
 assert(!all(dlg).some(e=>e.tag==='select'))
 const replace=all(dlg).find(e=>e.value==='replace')
 assert(all(dlg).find(e=>e.value==='fill').checked && !replace.checked)
 assert(!all(dlg).find(e=>e.type==='checkbox').checked)
 replace.checked=true;replace.onchange()
 const stills=all(dlg).find(e=>e.type==='checkbox');stills.checked=true;stills.onchange()
 assert.equal(dlg.querySelector('.totals').textContent,'将写回 1 集，跳过 0 集')
 await btn(dlg,'确认写回').onclick()
 assert(!dlg.open)
 await new Promise(resolve=>setImmediate(resolve))
 assert.deepEqual(post.map(x=>x[0]),['preview','apply'])
 assert.deepEqual(post[1][1],{seriesId:'s',groupId:group,previewId:'p2',writeMode:'replace',writeStills:true})
 assert(get.includes('jobs/job'))
 assert(all(ids.tasks).some(e=>e.textContent?.includes('文字成功 1，跳过 0，失败 0。剧照成功 0，未下载 1')))
 const panel=ids.tasks.children[0],head=panel.querySelector('.task-head'),fold=panel.querySelector('.fold')
 assert.equal(head.parent,panel); assert(!fold)
 await btn(head,'查看明细').onclick()
 const resultFold=dlg.querySelector('.fold')
 assert(head.querySelector('.taskText') && btn(head,'关闭') && !btn(head,'停止'))
 assert.match(html,/\.task\s*\{[^}]*flex-direction:column/)
 assert.match(html,/\.task \.fold\s*\{[^}]*width:100%/)
 assert.match(html,/\.task-results\s*\{[^}]*max-height:360px/)
 assert(has(resultFold,'S01E01') && has(resultFold,'文字 · 已更新') && has(resultFold,'剧照失败 · 宿主返回 HTTP 500'))
 await btn(dlg,'关闭').onclick()
 const ok=ctx.episodeResult({status:'ok',message:'S11E100 完成',imageStatus:'ok',imageMessage:'剧照已更新'})
 assert(has(ok,'剧照已更新') && has(ok,'S11E100'))
 assert(!all(ok).some(e=>e.textContent?.includes('剧照 剧照')))
 await btn(head,'关闭').onclick()
 assert.equal(ids.tasks.children.length,0)
 const conf=ctx.renderCard(mapped);
 assert(!all(conf).filter(e=>e.tag==='details').some(e=>e.open))
 assert(btn(conf,'预览写回')&&btn(conf,'取消映射')&&btn(conf,'忽略'))
 await btn(conf,'取消映射').onclick()
 assert(dlg.open);await btn(dlg,'确认取消映射').onclick()
 assert.equal(post.at(-1)[0],'unassign')
 responses.series.items=[series]
 await tabs.children[1].onclick()
 const suppressed=ctx.renderCard({...series,ignored:true})
 assert.equal(all(suppressed).filter(e=>e.tag==='button').length,1)
 await btn(suppressed,'取消忽略').onclick()
 assert.equal(post.at(-1)[1].ignored,false)
 assert(!btn(ctx.renderCard({...series,class:'subset'}),'采用'))
 const gm={typeName:'Digital',description:'B站版本 在emby中显示',platformMatch:true,platformName:'Netflix',specialCount:2};
 const multiple={...series,needsGroup:true,groupMeta:{[group]:gm},decision:{...series.decision,autoGroupId:group,state:'platform',exactCount:2,groups:[...series.decision.groups.slice(0,2),{name:'Temporadas',unavailable:true}]}};
 const ranked=ctx.renderCard(multiple);
 for(const label of ['Digital',gm.description,'含特别篇 2 集','与剧集平台一致 · Netflix','Temporadas'])assert(all(ranked).some(x=>x.textContent===label));
 assert.equal(all(ranked).filter(x=>x.textContent==='采用').length,1);
 assert(btn(ranked,'自动匹配并保存'));
 const partial={...multiple,mode:'manual',groupId:group,decision:{state:'no_exact',groups:[{id:group,name:'Original Parts',exact:false}]}};
 const partialCard=ctx.renderCard(partial)
 assert(!has(partialCard,'与剧集平台一致 · Netflix')&&has(partialCard,gm.description))
 ctx.showPlans([{v:partial,pv:{...responses.preview,groupMeta:gm}}],true)
 assert(!has(dlg,'与剧集平台一致 · Netflix'))
 await btn(dlg,'取消').onclick()
 ctx.showPlans([{v:multiple,pv:{...responses.preview,groupMeta:gm}}],true)
 assert(has(dlg,'与剧集平台一致 · Netflix'))
 await btn(dlg,'取消').onclick()
 const stale=ctx.renderCard({...partial,stale:true})
 assert(has(stale,'待复核') && stale.querySelector('.warn').parent===stale && !stale.querySelector('.fold').open)

 const review=ctx.renderCard({...series,needsGroup:true,warning:'季数更少',needsConfirm:true});
 assert(!btn(review,'自动匹配并保存'));
 assert(review.querySelector('.warn') && has(review,'季数更少'))
 assert(review.querySelector('.compare') && !review.querySelector('.compare').open)
 assert(!review.querySelector('.cand-title'))
 assert.match(html,/\.card\.review\{[^}]*var\(--tint\)/)
 assert.match(html,/\.warn\{color:var\(--warn\);background:var\(--warnbg\)/)
 pick(review)
 responses.preview={...saved,warning:'季数更少'};
 await btn(review,'采用').onclick();
 assert(dlg.open && dlg.querySelector('.warn') && !dlg.querySelector('.options'));
 await btn(dlg,'取消').onclick();
 await scanResultsTest()
 await issueIgnoreTest()
 await issueRetryTest()
 await offlineIssuesTest()
 await lookupTest()
 await liveLookupTest()
 await batchTests()
 await offline()
 await repro('')
 await repro('#after-write')
 console.log('UI OK: library lookup, single detection, stop and throttle, settings-only cache, scan modes, page selection, batch preview, assignment, ignore/restore, serial writes, cancellation, in-place remapping, read-only episode metadata, seasons, stale revision, adopt only, configured-only write, single selection, manual entry, disabled groups, preview target, overview, navigation, shortcuts, counters, filters, theme, CSRF, notices, platform, folding, dialogs, jobs, episode grid, offline preview')
}

async function scanResultsTest(){
 const {ids,ctx,init}=setup(html,fetch)
 await init()
 const selected={...series,mode:'manual',groupId:group,groupName:'Chinese broadcast order',needsConfirm:true,
   warning:'分季差异',written:{ok:0,skipped:130,images:130}}
 for(const filter of ['all','configured']){
   ctx.selectFilter(filter)
   const card=ctx.renderCard(selected)
   assert(!card.className.includes('review')&&!card.querySelector('.warn')&&!has(card,'待复核'))
   if(filter==='all')assert(has(card,'已映射'))
   else {
     assert(has(card,'已写回')&&has(card,'上次写回 · 文字成功 0 集，跳过 130 集，剧照成功 130 张'))
     assert(has(ctx.renderCard({...selected,written:null}),'待写回'))
   }
   const stale=ctx.renderCard({...selected,stale:true})
   assert(has(stale,'待复核')&&stale.querySelector('.warn')&&!has(stale,'已写回'))
 }
 ctx.selectFilter('all')
 const open=ctx.renderCard({...selected,groupId:'',mode:'open',written:null})
 assert(has(open,'待复核')&&open.querySelector('.warn'))
 const reason='本地分集异常：第 0 集（S1E0）集号无效'
 const card=ctx.renderCard({...series,class:'subset',note:reason,hasSpecials:true,needsGroup:true,
   decision:{...series.decision,autoGroupId:group,groups:[series.decision.groups[0],{id:'bad',name:'异常组',reason:'TMDB 未找到该剧集组',unavailable:true}]}})
 assert(has(card,'第 0 季特别篇未计入正片')&&btn(card,'重试此剧')&&!btn(card,'自动匹配并保存'))
 assert(has(card,'bad · TMDB 未找到该剧集组'))
 const options=all(card).filter(e=>e.type==='radio')
 assert(!options[0].disabled&&options[1].disabled)
 ctx.renderDetectState({detect:{state:'done',finishedAt:10,total:16,checked:16,incomplete:15}})
 assert.match(ids.detectInfo.textContent,/已完成，15 部数据不完整/)
 assert(ids.resumeBar.hidden)
 let reads=0, retry
 ctx.api=async path=>{
   assert.match(path,/filter=incomplete/);reads++
   return {total:2,items:[{seriesId:String(reads),name:'双峰',note:reason}]}
 }
 ctx.showIssues(2);assert(!ids.issues.hidden&&!reads)
 ids.issues.open=true;await ids.issues.ontoggle()
 assert(has(ids.issues,'双峰')&&has(ids.issues,reason));assert.equal(reads,2)
 ctx.post=async(path,req)=>{assert.equal(path,'detect');retry=req;return {jobId:'j'}}
 ctx.watchSingle=id=>assert.equal(id,'j')
 await btn(card,'重试此剧').onclick()
 assert.deepEqual(JSON.parse(JSON.stringify(retry)),{mode:'force',seriesIds:['s']})
 ctx.showIssues(0);assert(ids.issues.hidden&&!ids.issues.open)
 ctx.api=async()=>({libraries:[{id:'1',name:'国产剧集',count:100},{id:'23286',name:'日韩剧集',count:167},{id:'42',name:'库 42',count:1}],all:268,filtered:268})
 await ctx.forceDialog()
 const box=ids.actionDialog,lib=all(box).find(e=>e.tag==='select')
 assert(has(box,'国产剧集 · 100 部')&&has(box,'日韩剧集 · 167 部')&&has(box,'未命名媒体库 · 1 部'))
 assert(!all(box).some(e=>/库 \d+/.test(e.textContent)))
 lib.value='23286';lib.onchange();assert(has(box,'日韩剧集'))
 console.log('UI OK: review, receipts, reasons, partial candidates, single retry, scope names')
}

function issueUI(ids){
 const box=ids.issues,dialog=ids.actionDialog,progress=ids.ignoring
 const checks=()=>all(box).filter(e=>e.type==='checkbox')
 const rows=()=>checks().slice(1),master=()=>checks()[0],retry=()=>btn(box,'重试'),ignore=()=>btn(box,'忽略')
 const open=async(on=true)=>{box.open=on;await box.ontoggle()}
 const finish=async()=>{
   for(let i=0;i<30&&!progress.hidden;i++)await flush()
   assert(progress.hidden&&!box.inert)
 }
 const confirm=async()=>{await ignore().onclick();await btn(dialog,'确认忽略').onclick()}
 const count=(k,n)=>{
   assert(has(box,n+' 部识别不完整')&&has(box,'已选 '+k+' / '+n+' 部'))
   assert.equal(rows().length,n);assert.equal(rows().filter(c=>c.checked).length,k)
   assert.equal(master().checked,k===n);assert.equal(master().indeterminate,k>0&&k<n)
   assert.equal(!!retry().disabled,!k);assert.equal(!!ignore().disabled,!k)
 }
 return {box,dialog,progress,checks,rows,master,retry,ignore,open,finish,confirm,count}
}
async function issueIgnoreTest(){
 const id='6756e6ffabc1230000dcba98'
 const shows=['双峰','大侦探波洛','亲爱的·客栈','中餐厅','加菲猫的幸福生活'].map((name,i)=>({
   ...series,name,seriesId:String(i),note:i?'候选组 '+id+' 详情获取失败：TMDB 分集数据不完整':'本地分集异常：第 0 集（S1E0）集号无效，无法确认是否为正片',ignored:false
 }))
 const posts=[],pages=[]
 let hold,release,fail='',duplicate=false,active=0,peak=0
 const mock=async(url,opts)=>{
   const path=url.pathname.split('/tvgroup/')[1],q=url.searchParams
   const send=(o,status=200)=>new Response(JSON.stringify(o),{status,headers:{'content-type':'application/json','X-Nova-CSRF-Cookie':'nova_csrf_12345678'}})
   const pending=shows.filter(v=>!v.ignored),ignored=shows.filter(v=>v.ignored)
   if(path==='status')return send({...responses.status,counts:{total:shows.length,incomplete:pending.length,ignored:ignored.length}})
   if(path==='series'){
     if(q.get('filter')==='ignored')return send({items:ignored,total:ignored.length})
     assert.equal(q.get('filter'),'incomplete')
     const offset=Number(q.get('offset'))
     pages.push(offset)
     const start=duplicate?0:offset
     return send({items:pending.slice(start,start+2),total:pending.length})
   }
   assert.equal(path,'ignore');assert.equal(opts.method,'POST')
   assert.equal(opts.headers.get('X-Nova-CSRF'),'inst')
   const body=JSON.parse(opts.body)
   posts.push(body)
   peak=Math.max(peak,++active)
   try{
     if(hold){hold=false;await new Promise(resolve=>release=resolve)}
     if(body.seriesId===fail)return send({error:{message:'保存映射失败'}},500)
     shows[body.seriesId].ignored=body.ignored
     return send({ignored:body.ignored})
   }finally{active--}
 }
 const {ids,tabs,init}=setup(html,mock)
 const {box,dialog,progress,checks,rows,master,retry,ignore,open,finish,confirm,count}=issueUI(ids)
 await init()
 assert(!box.hidden&&!box.open&&!pages.length&&has(box,'查看原因')&&has(box,'5 部识别不完整'))
 assert(all(box).some(e=>e.tag==='svg'))
 duplicate=true;await open();duplicate=false
 assert(!posts.length&&!ignore()&&all(box).some(n=>n.textContent?.includes('列表已变化')))
 await open(false);pages.length=0;await open()
 assert.deepEqual(pages,[0,2,4]);assert(has(box,'收起'));count(0,5)
 assert.deepEqual(all(box).filter(e=>e.tag==='button').map(e=>e.textContent),['重试','忽略'])
 assert(ignore().className.includes('primary')&&!retry().className.includes('primary'))
 assert.equal(master()['aria-label'],'全选全部 5 部')
 for(const [i,c] of rows().entries()){
   const row=c.parent
   assert.equal(row.tag,'label');assert.equal(row.children[0],c)
   assert(row.children[1].tag==='strong'&&has(row,shows[i].name))
   assert(!all(row).some(e=>e.tag==='button'))
   assert(row.title.includes(shows[i].note)&&c['aria-label'].includes(shows[i].note))
   if(i)assert(row.children[2].textContent.includes('6756e6ff…')&&!row.children[2].textContent.includes(id))
 }
 assert.match(html,/\.issueRows\{max-height:360px;overflow:auto/)
 assert.match(html,/@media\(max-width:570px\)\{[^@]*\.issueRows\{max-height:50vh/)
 assert.match(html,/\.issueRows label\{display:grid;grid-template-columns:auto minmax\(0,1fr\)/)
 assert.match(html,/\.issueRows span\{overflow:hidden;text-overflow:ellipsis;white-space:nowrap/)
 assert.match(html,/#issues \.btn,#ignoring \.btn\{min-height:44px/)
 assert.match(html,/:focus-visible\{outline:2px solid/)
 await retry().onclick();await ignore().onclick();assert(!dialog.open&&!posts.length)
 toggle(rows()[0]);count(1,5);await open(false);assert(has(box,'查看原因'));await open();count(1,5)
 await ignore().onclick();assert(dialog.open&&all(dialog).some(e=>e.textContent?.includes('已勾选的 1 部剧')))
 await btn(dialog,'确认忽略').onclick();await finish()
 assert.deepEqual(posts,[{seriesId:'0',ignored:true,incompleteOnly:true}]);count(0,4)
 assert(!has(box,'双峰')&&counts(ids)[3]===1)
 await tabs.children[4].onclick();assert.equal(cards(ids.list).length,1)
 await btn(ids.list,'取消忽略').onclick()
 assert.deepEqual(posts[1],{seriesId:'0',ignored:false});count(0,5)
 assert(has(box,'双峰')&&!cards(ids.list).length)
 posts.length=0;toggle(master());count(5,5);toggle(master(),false);count(0,5);toggle(master())
 await ignore().onclick()
 assert(dialog.open&&all(dialog).some(e=>/将忽略已勾选的 5 部剧.*保留已有映射和元数据补缺能力.*不会删除映射或写回数据.*「已忽略」页取消忽略/.test(e.textContent)))
 await btn(dialog,'取消').onclick();assert(!dialog.open&&!posts.length);count(5,5)
 fail='1';hold=true;await confirm()
 assert(!dialog.open&&box.inert&&!progress.hidden&&has(progress,'正在忽略 · 双峰（1 / 5）'))
 assert(checks().every(c=>c.disabled)&&ignore().disabled&&retry().disabled)
 await ignore().onclick();await retry().onclick();assert(!dialog.open&&posts.length===1)
 release();await finish();assert.equal(peak,1)
 assert.deepEqual(posts,shows.map(({seriesId})=>({seriesId,ignored:true,incompleteOnly:true})))
 assert.match(ids.result.textContent,/已忽略 4 \/ 5 部。1 部失败：大侦探波洛 · 保存映射失败/)
 count(1,1);assert(has(box,'大侦探波洛')&&cards(ids.list).length===4&&counts(ids)[3]===4)
 fail='';await confirm();await finish()
 assert(box.hidden&&!box.open&&!box.children.length&&cards(ids.list).length===5)
 assert.equal(ids.result.role,'status');assert.equal(counts(ids)[3],5)
 for(let i=0;i<2;i++)await btn(ids.list,'取消忽略').onclick()
 assert(!box.hidden&&has(box,'2 部识别不完整'));await open();count(0,2)
 posts.length=0;hold=true;toggle(master());await confirm()
 await btn(progress,'停止后续提交').onclick();release();await finish()
 assert(posts.length===1&&ids.result.textContent.includes('已停止后续提交'));count(1,1)
 await confirm();await finish();assert(box.hidden&&counts(ids)[3]===5)
 console.log('UI OK: compact rows, mobile scroll, lazy 3-page snapshot, selection, confirmation, serial ignore, failure selection, stop, restore')
}
async function issueRetryTest(){
 const shows=['甲','乙','丙','丁','戊'].map((name,i)=>({seriesId:String(i),name,note:'原始原因'}))
 const calls=[],jobs=[],resume={checked:5,total:12,mode:'force'}
 let release,hold=true,cancelled=false,active=0,peak=0
 const {ids,init,ctx}=setup(html,async(url,opts)=>{
   const send=o=>new Response(JSON.stringify(o),{headers:{'content-type':'application/json'}})
   const path=url.pathname.split('/tvgroup/')[1],items=shows.filter(v=>v.note)
   if(path==='status')return send({...responses.status,resumable:resume,counts:{incomplete:items.length}})
   if(path==='series')return send({items,total:items.length})
   if(path==='detect'){
     const req=JSON.parse(opts.body);calls.push(req);peak=Math.max(peak,++active)
     return send({jobId:'job'+req.seriesIds[0]})
   }
   if(path.endsWith('cancel')){jobs.push(path);cancelled=true;release();return send({})}
   jobs.push(path)
   const v=shows[Number(path.at(-1))]
   if(hold){hold=false;await new Promise(r=>release=r)}
   active--
   if(cancelled)return send({state:'cancelled'})
   if(v.name==='丙'){v.note='核对后仍缺少季号';return send({state:'done',incomplete:1})}
   if(v.name==='丁')return send({state:'failed',failed:1,error:'服务暂不可用'})
   v.note='';return send({state:'done',ok:1})
 })
 const {box,rows,checks,master,retry,ignore,open,progress,count}=issueUI(ids)
 await init();await open();toggle(master());toggle(rows()[1],false);count(4,5)
 const pending=retry().onclick();await flush()
 assert(!progress.hidden&&has(progress,'正在重试 · 甲（1 / 4）'))
 assert(checks().every(c=>c.disabled)&&ignore().disabled&&retry().disabled)
 await retry().onclick();assert.equal(calls.length,1);release();await pending
 assert.equal(peak,1)
 assert.deepEqual(calls,['0','2','3','4'].map(id=>({mode:'force',seriesIds:[id]})))
 assert.deepEqual(jobs,['jobs/job0','jobs/job2','jobs/job3','jobs/job4'])
 assert.match(ids.result.textContent,/已解决 2 \/ 4 部。1 部仍不完整。1 部失败：丁 · 服务暂不可用/)
 count(2,3);assert(has(box,'核对后仍缺少季号')&&!rows()[0].checked)
 assert(progress.hidden&&!box.inert&&!ids.resumeBar.hidden&&ids.btnResume.textContent.includes('5 / 12'))
 hold=true;const pendingStop=retry().onclick();await flush()
 await btn(progress,'停止重试').onclick();await pendingStop
 assert(cancelled&&jobs.at(-1)==='jobs/job2/cancel'&&calls.length===5&&progress.hidden)
 assert(ids.result.textContent.includes('已停止后续提交'));count(2,3)
 toggle(master(),false);toggle(rows()[0]);await retry().onclick();assert.equal(calls.length,6)
 assert.equal(vm.runInContext('S.filter',ctx),'overview')
 console.log('UI OK: forced single jobs only, serial retry, progress, stop current, mixed results, updated reasons, checkpoint preserved')
}
async function offlineIssuesTest(){
 const {ctx,ids,tabs,init}=setup(fs.readFileSync(__dirname+'/ui-preview.html','utf8'),()=>{throw Error('network')})
 ctx.location.hash='#incomplete';ctx.setTimeout=f=>setTimeout(f,1)
 const {box,rows,master,retry,open,finish,confirm,count}=issueUI(ids)
 await init();assert(!box.open);await open();count(0,21)
 assert(all(box).some(e=>e.textContent?.includes('S1E0')))
 assert(has(box,'候选组 播出顺序 · TMDB 分集数据不完整'))
 toggle(rows().find(c=>c.parent.title.startsWith('纸房子 · ')));await confirm();await finish();count(0,20)
 await tabs.children[4].onclick()
 const card=cards(ids.list).find(c=>c.querySelector('.t').textContent.includes('纸房子'))
 await btn(card,'取消忽略').onclick();count(0,21)
 await tabs.children[2].onclick()
 assert(has(ids.list,'上次写回 · 文字成功 0 集，跳过 48 集，剧照成功 48 张'))
 toggle(master());await retry().onclick()
 assert.match(ids.result.textContent,/已解决 8 \/ 21 部。7 部仍不完整。6 部失败/)
 count(13,13);await confirm();await finish();assert(box.hidden)
 console.log('UI OK: 21 offline samples, mixed retry outcomes, mapped receipt after restore, banner removal')
}

function toggle(input,on=true){input.checked=on;input.onchange()}
async function lookupTest(){
 const source=fs.readFileSync(__dirname+'/ui-preview.html','utf8')
 const {ids,ctx,init}=setup(source,()=>{throw Error('network')})
 ctx.setTimeout=f=>setTimeout(f,2)
 await init()
 const dlg=ids.actionDialog,open=ids.quick.children.at(-1),wait=()=>new Promise(r=>setTimeout(r,35))
 assert(has(open,'查找并检测剧集'))
 open.onclick();assert(dlg.open)
 const input=all(dlg).find(e=>e.type==='search')
 async function search(q){input.value=q;input.oninput();await wait()}
 await search('不存在')
 assert(has(dlg,'离线样例中没有这部剧，试试「诛仙」或「无职转生」。'))
 await search('诛仙')
 assert(has(dlg,'诛仙 (2022)')&&has(dlg,'未检测')&&has(dlg,'以下剧集、TMDB ID 和检测结果均为模拟数据。'))
 const api=ctx.api
 ctx.api=async()=>{throw Error('宿主请求失败')}
 await search('错误')
 assert(has(dlg,'宿主请求失败'))
 ctx.api=api
 await search('无职转生')
 const buttons=all(dlg).filter(e=>e.textContent==='检测此剧')
 assert.equal(buttons.length,2)
 assert(!buttons[0].disabled&&buttons[1].disabled&&has(dlg,'未检测'))
 assert(has(dlg,'缺少 TMDB ID，请先在 NovaEmby 中补全 TMDB ID'))
 const post=ctx.post
 let body
 ctx.post=async(url,req)=>{if(url==='detect')body=req;return post(url,req)}
 await buttons[0].onclick()
 assert.deepEqual(JSON.parse(JSON.stringify(body)),{mode:'full',seriesIds:['94664']})
 assert(!dlg.open&&ids.scanText.textContent.includes('正在检测 无职转生'))
 await wait()
 assert.equal(ids.q.value,'无职转生')
 assert.equal(ids.section.textContent,'全部剧集')
 assert(!ids.resumeBar.hidden&&cards(ids.list).length===1)
 assert(has(ids.list,'与主条目一致')&&has(ids.list,'手动指定剧集组'))
 pick(ids.list);await btn(ids.list,'采用').onclick();await btn(dlg,'确认采用').onclick()
 assert(btn(ids.list,'预览写回'))
 await btn(ids.list,'预览写回').onclick()
 assert(dlg.open&&btn(dlg,'确认写回'))
 await btn(dlg,'取消').onclick()
 ids.q.value='纸房子';ids.q.oninput();await wait()
 assert(cards(ids.list).length===1&&has(ids.list,'TMDB 71446'))
 open.onclick()
 const again=all(dlg).find(e=>e.type==='search')
 again.value='诛仙';again.onkeydown({key:'Enter',preventDefault(){}})
 await wait()
 await btn(dlg,'检测此剧').onclick();await wait()
 assert(has(ids.list,'需要剧集组')&&has(ids.list,'分季版')&&ids.q.value==='诛仙')
}
async function liveLookupTest(){
 const {ids,ctx,init}=setup(html,()=>{throw Error('network')})
 ctx.setTimeout=f=>setTimeout(f,2)
 let state='running',requested='',cancels=0,lookups=0
 ctx.fetch=async(url,opts)=>{
   const path=url.pathname.split('/tvgroup/')[1]
   const send=data=>new Response(JSON.stringify(data),{headers:{'Content-Type':'application/json'}})
   if(path==='status')return send(responses.status)
   if(path==='lookup'){
     lookups++;requested=url.searchParams.get('q')
     assert.equal(url.searchParams.get('limit'),'20')
     return send({items:requested==='诛仙'?[{seriesId:'local',name:'诛仙',year:2022,tv:1234}]:[]})
   }
   if(path==='detect'){
     assert.deepEqual(JSON.parse(opts.body),{mode:'full',seriesIds:['local']})
     return send({jobId:'one'})
   }
   if(path==='jobs/one/cancel'){cancels++;state='cancelled';return send({})}
   if(path==='jobs/one')return send({state,error:state==='failed'?'TMDB 限流，请稍后重试':''})
   throw Error(path)
 }
 await init()
 const dlg=ids.actionDialog,open=ids.quick.children.at(-1)
 const wait=()=>new Promise(r=>setTimeout(r,30))
 const search=q=>{const input=all(dlg).find(e=>e.type==='search');input.value=q;input.oninput()}
 open.onclick();search('a');search('b');await wait()
 assert.equal(lookups,1);assert.equal(requested,'b')
 assert(has(dlg,'NovaEmby 媒体库中没有找到该剧'))
 search('  诛仙  ');await wait()
 assert(has(dlg,'诛仙 (2022)')&&has(dlg,'TMDB 1234'))
 await btn(dlg,'检测此剧').onclick()
 await ids.btnStop.onclick();await wait()
 assert.equal(cancels,1)
 assert(has(ids.result,'已停止检测 诛仙')&&!open.disabled)
 state='failed';open.onclick();search('诛仙');await wait()
 await btn(dlg,'检测此剧').onclick();await wait()
 assert(has(ids.result,'TMDB 限流，请稍后重试')&&!open.disabled&&ids.section.textContent==='总览')
}
async function batchTests(){
 const mapped=['a','b','c'].map((id,i)=>({...series,name:id,seriesId:id,groupId:group,mode:'manual',rev:2,stale:i===0}))
 const calls=[],pages=[]
 let fail='',clock=0,hold=null
 const mock=async(url,opts)=>{
   const path=url.pathname.split('/tvgroup/')[1],body=JSON.parse(opts.body||'{}')
   if(opts.method==='POST')assert.equal(opts.headers.get('X-Nova-CSRF'),'inst')
   const send=o=>new Response(JSON.stringify(o),{headers:{'content-type':'application/json','X-Nova-CSRF-Cookie':'nova_csrf_12345678'}})
   if(path==='status')return send(responses.status)
   if(path==='series'){
     const offset=Number(url.searchParams.get('offset'))
     pages.push(offset)
     return send({items:mapped.slice(offset,offset+2),total:3})
   }
   calls.push([path,body])
   if(path==='preview'){
     if(fail==='abort')return new Promise((resolve,reject)=>opts.signal.addEventListener('abort',()=>reject(Error('aborted'))))
     return send({...responses.preview,seriesId:body.seriesId,previewId:'pv'+body.seriesId,revision:fail==='rev'?1:2,
       expiresAt:fail==='ttl'?1:Math.floor(Date.now()/1000)+900,warning:'',writeMode:'fill'})
   }
   if(path==='apply')return send({id:body.seriesId,kind:'apply'})
   if(path.endsWith('cancel')){hold?.();return send({})}
   if(fail==='stop')await new Promise(r=>hold=r)
   clock++
   return send({...responses['jobs/job'],state:fail==='stop'?'cancelled':fail==='job'?'failed':'done'})
 }
 const {ctx,ids,tabs,init}=setup(html,mock)
 await init();vm.runInContext('S.limit=2',ctx)
 await tabs.children[2].onclick()
 const master=ids.batch.querySelector('.check'),dlg=ids.actionDialog
 const batch=btn(ids.batch,'批量预览写回')
 assert(batch.disabled&&!ids.batch.hidden)
 toggle(ids.list.querySelector('.check'))
 assert(master.indeterminate&&!master.checked)
 toggle(master)
 assert(!master.indeterminate&&master.checked)
 await btn(ids.more,'下一页').onclick()
 assert.equal(pages.at(-1),2)
 assert(!master.checked&&batch.disabled&&cards(ids.list).length===1)
 await btn(ids.more,'上一页').onclick()
 toggle(master)
 for(fail of ['rev','ttl']){
   await batch.onclick()
   assert(!dlg.open&&!ids.result.hidden)
 }
 fail='abort'
 const pending=batch.onclick()
 await btn(ids.batch,'取消预览').onclick()
 await pending
 assert(!dlg.open&&!master.disabled)
 for(fail of ['','job','stop']){
   calls.length=0
   toggle(master)
   await batch.onclick()
   assert.deepEqual(calls.map(c=>c[0]),['preview','preview'])
   const confirm=btn(dlg,'确认批量写回')
   assert(dlg.open&&confirm.disabled&&dlg.querySelector('.warn'))
   const options=all(dlg.querySelector('.options'))
   assert(options.find(e=>e.value==='fill').checked && !options.find(e=>e.value==='replace').checked)
   assert(!options.find(e=>e.type==='checkbox').checked)
   toggle(dlg.querySelector('.batchplan').querySelector('.check'))
   toggle(all(dlg).find(e=>e.value==='replace'))
   toggle(options.find(e=>e.type==='checkbox'))
   assert(!confirm.disabled)
   assert.equal(dlg.querySelector('.totals').textContent,'2 部 · 将写回 2 集，跳过 0 集')
   await confirm.onclick()
   if(fail==='stop')await btn(ids.tasks,'停止批量写回').onclick()
   await flush();await flush()
   const submitted=calls.filter(c=>c[0]==='apply').map(c=>c[1])
   assert.deepEqual(submitted.map(b=>b.previewId),fail?['pva']:['pva','pvb'])
   assert(submitted.every(b=>b.writeMode==='replace'&&b.writeStills===true&&b.groupId===group))
   if(!fail)assert.deepEqual(calls.slice(2).map(c=>c[0]),['apply','jobs/a','apply','jobs/b'])
   assert(!master.disabled&&!master.checked)
   await btn(ids.tasks,'关闭').onclick()
 }
 assert.equal(clock,4)
}

async function offline(){
 const source=fs.readFileSync(__dirname+'/ui-preview.html','utf8');
 assert(source.includes("connect-src 'none'")&&!source.includes('location.origin'))
 const {ids,tabs,init,ctx}=setup(source,()=>{throw Error('unexpected network')})
 await init()
 assert.equal(ids.section.textContent,'总览')
 assert(!ids.overview.hidden && ids.library.hidden)
 assert.equal(ids.percent.textContent,'75%')
 assert.equal(ids.fraction.textContent,'已处理 9 / 12')
 assert.deepEqual(counts(ids),[2,7,1,2])
 await ids.metrics.children[1].onclick()
 assert(ids.overview.hidden && !ids.library.hidden)
 assert.equal(ids.section.textContent,'已映射')
 checkNav(tabs)
 const list=ids.list,dlg=ids.actionDialog
 assert.equal(cards(list).length,7)
 assert(has(cards(list)[0],'待复核')&&cards(list)[0].querySelector('.t').textContent.includes('华山论剑'))
 assert(has(list,'与剧集平台一致 · Netflix')&&has(list,'含特别篇 2 集'))
 const row=(name,root=list)=>all(root).find(e=>e.className?.split(' ').includes('cand-row')&&has(e,name))
 assert(!has(row('Original Parts'),'与剧集平台一致 · Netflix'))
 assert(!has(row('Italian Parts'),'与剧集平台一致 · Netflix'))
 assert(row('Temporadas').querySelector('.pick').disabled)
 assert(!row('Temporadas').onclick)
 assert(cards(list)[1].querySelector('.choice-bar').hidden)
 const moneyHeist=row('Italian Parts').closest('.card')
 pick(moneyHeist,1)
 assert(!moneyHeist.querySelector('.choice-bar').hidden&&cards(list)[1].querySelector('.choice-bar').hidden)
 ids.demoTask.onclick();await flush()
 assert(!ids.tasks.querySelector('.task-results'))
 await btn(ids.tasks,'查看明细').onclick()
 assert.equal(dlg.querySelector('.task-results').children.length,114)
 assert(has(dlg,'剧照已更新'))
 await btn(dlg,'关闭').onclick()
 ids.demoBatch.onclick();ids.demoBatch.onclick()
 assert.equal(ids.tasks.children.length,1)
 await btn(ids.tasks,'查看明细').onclick()
 assert.equal(all(dlg).filter(e=>e.tag==='details').length,40)
 assert(dlg.querySelector('.fold').className.includes('issue'))
 assert(!all(dlg).some(e=>e.className==='episode'))
 await btn(dlg,'关闭').onclick()
 await tabs.children[1].onclick()
 assert(has(list,'B站版本 在emby中显示')&&!has(list,'与剧集平台一致 · Cartoon Network'))
 await tabs.children[3].onclick()
 assert.equal(all(list).filter(x=>x.textContent==='采用').length,1)
 assert(!btn(list,'预览写回'))
 assert(list.querySelector('.choice-bar').hidden)
 for(const name of ['VOD','Chronological','Czech TV']){
   assert(!btn(row(name),'采用'))
   pick(row(name))
   assert(!dlg.open&&!list.querySelector('.choice-bar').hidden&&has(list,'已选 · '+name))
   await btn(list,'采用').onclick()
   assert(has(dlg,'唐顿庄园 · '+name))
   assert(dlg.open&&dlg.querySelector('.pv-list').children.length===52)
   await btn(dlg,'取消').onclick()
 }
 pick(row('VOD'))
 await btn(list,'采用').onclick()
 assert(has(dlg,'唐顿庄园 · VOD')&&!dlg.querySelector('.options'))
 await btn(dlg,'确认采用').onclick()
 assert(!dlg.open && has(list,'暂无有相关候选的结构差异。'))
 checkNav(tabs)
 await tabs.children[0].onclick()
 assert.deepEqual(counts(ids),[2,8,0,2])
 assert.equal(ids.percent.textContent,'83%')
 await tabs.children[4].onclick()
 assert(btn(list,'取消忽略'))
 await tabs.children[5].onclick()
 assert.equal(list.children.length,14)
 assert(!btn(list,'预览写回'))
 await tabs.children[2].onclick()
 const downton=cards(list).find(card=>card.querySelector('.t').textContent.includes('唐顿庄园'))
 assert(has(downton,'VOD'))
 const meta=downton.querySelector('.metadata')
 meta.open=true;await meta.ontoggle()
 assert.equal(meta.querySelector('.seasons').children.length,6)
 assert(has(meta,'已锁定'))
 meta.querySelector('.seasons').children[1].onclick()
 assert(has(meta,'S02E09')&&has(meta,'所选组无对应分集'))
 meta.open=false;await meta.ontoggle()
 await btn(downton,'预览写回').onclick()
 assert(dlg.open && has(dlg,'唐顿庄园 · VOD') && dlg.querySelector('.options'))
 await btn(dlg,'取消').onclick()
 const master=ids.batch.querySelector('.check')
 const old=cards(list).find(card=>card.querySelector('.t').textContent.includes('我推的孩子'))
 toggle(master)
 const firstCard=list.children[0]
 old.querySelector('.alternatives').open=true
 pick(row('Seasons',old))
 await btn(old,'采用').onclick()
 await btn(dlg,'确认采用').onclick()
 assert.equal(firstCard,list.children[0])
 const changed=row('Crunchyroll').closest('.card')
 assert(changed.querySelector('.alternatives').open&&changed.querySelector('.saved'))
 assert(changed.querySelector('.check').checked&&master.checked&&has(changed.querySelector('.box'),'Seasons'))
 await btn(changed,'预览写回').onclick()
 assert(dlg.open&&has(dlg,'我推的孩子 · Seasons'))
 await btn(dlg,'取消').onclick()
 await tabs.children[1].onclick()
 toggle(master)
 assert(btn(ids.batch,'批量采用').disabled)
 await btn(ids.batch,'批量忽略').onclick()
 assert(dlg.open&&!dlg.querySelector('.options'))
 await btn(dlg,'取消').onclick()
 toggle(master,false)
 pick(row('Classic'))
 assert(master.indeterminate)
 pick(row('CN'))
 assert(master.checked)
 await btn(ids.batch,'批量采用').onclick()
 assert(dlg.open&&has(dlg,'憨豆先生动画版 · Classic')&&has(dlg,'新猫和老鼠 · CN'))
 assert(!dlg.querySelector('.options')&&btn(dlg,'确认批量采用').disabled)
 toggle(dlg.querySelector('.check'))
 await btn(dlg,'确认批量采用').onclick()
 assert(!dlg.open&&ids.batch.hidden)
 await tabs.children[2].onclick()
 assert.equal(cards(list).length,10)
 toggle(master)
 await btn(ids.batch,'批量忽略').onclick()
 await btn(dlg,'确认批量忽略').onclick()
 await tabs.children[4].onclick()
 assert.equal(list.children.length,12)
 toggle(master)
 await btn(ids.batch,'批量取消忽略').onclick()
 await btn(dlg,'确认批量取消忽略').onclick()
 assert(ids.batch.hidden)
 await tabs.children[2].onclick()
 assert.equal(cards(list).length,10)
 assert(!ids.resumeBar.hidden)
 assert.match(ids.btnResume.textContent,/5 \/ 12/)
 await ids.scanMenu.children[2].onclick()
 assert(has(dlg,'全部未忽略剧集')&&has(dlg,'14 部')&&has(dlg,'21 次')&&has(dlg,'3 秒'))
 const scopes=all(dlg).filter(e=>e.name==='scope')
 assert.equal(scopes.length,4)
 assert(scopes[3].checked)
 scopes[1].checked=true;scopes[1].onchange()
 assert(has(dlg,'10 部')&&has(dlg,'15 次')&&has(dlg,'2 秒'))
 const library=all(dlg).find(e=>e.tag==='select')
 assert(library.hidden)
 scopes[2].checked=true;scopes[2].onchange()
 assert(!library.hidden)
 library.value='2';library.onchange()
 assert(has(dlg,'3 次'))
 await btn(dlg,'取消').onclick()
 const savedApi=ctx.api
 ctx.api=async()=>({libraries:[],filtered:813,all:811})
 await ctx.forceDialog()
 assert(has(dlg,'这是长任务，可暂停并续扫。建议先使用增量或全量识别，沿用缓存。')||all(dlg).some(e=>e.textContent?.includes('这是长任务，可暂停并续扫')))
 await btn(dlg,'取消').onclick()
 ctx.api=savedApi
 ids.btnDiscard.onclick();await btn(dlg,'确认放弃').onclick()
 assert(ids.resumeBar.hidden)
 const watch=ctx.watchDetect
 ctx.watchDetect=()=>{}
 await ctx.runDetect('incremental')
 const st=await ctx.loadStatus()
 assert.equal(st.cacheHours,72)
 assert.equal(st.detect.mode,'incremental')
 ctx.watchDetect=watch
 await ctx.post('detect/stop',{})
 const d=await ctx.post('detect',{})
 await ctx.post('detect/stop',{})
 assert.equal((await ctx.api('/api/tvgroup/jobs/'+d.jobId)).state,'cancelled')
 ids.demoCurrent.onclick()
 await new Promise(r=>setTimeout(r,30))
 assert(has(list,'上次写回 · 48 集已是最新，无需更新'))
 assert(has(ids.tasks,'纸房子 · 全部 48 集已是最新，无需更新'))
 assert(!all(list).some(e=>e.textContent?.includes('文字成功 0 集')))
 const current=cards(list).find(c=>has(c,'上次写回 · 48 集已是最新，无需更新'))
 btn(ids.batch,'仅选待写回').onclick()
 assert(!current.querySelector('.check').checked)
 await btn(current,'重新预览写回').onclick()
 assert(has(dlg,'本次包含 1 部已写回的剧集。请确认是否需要再次写回。'))
 await btn(dlg,'取消').onclick()
}
run().catch(e=>{console.error(e);process.exitCode=1})

async function repro(hash){
 const src=fs.readFileSync(__dirname+'/ui-preview.html','utf8')
 const {ids,tabs,init,ctx}=setup(src,()=>{throw Error('network')})
 ctx.location.hash=hash
 ctx.setTimeout=f=>setTimeout(f,1)
 await init()
 const list=ids.list,dlg=ids.actionDialog,bar=ids.batch,master=bar.querySelector('.check')
 const cards=()=>all(list).filter(e=>e.tag==='article')
 const row=name=>all(list).find(e=>e.className?.split(' ').includes('cand-row')&&has(e,name))
 function groups(...n){
   const counts=list.children.map(e=>e.children[0].children.slice(1,3).map(x=>x.textContent).join(' '))
   assert.deepEqual(counts,n)
 }
 async function write(n){
   await btn(bar,'批量预览写回').onclick()
   const plans=all(dlg).filter(n=>n.className==='batchplan')
   assert.equal(plans.length,n)
   if(n===8)assert(has(dlg,'唐顿庄园 · VOD'))
   if(n===2)assert(has(dlg,'新猫和老鼠 · CN')&&has(dlg,'憨豆先生动画版 · Classic'))
   for(const p of plans){const c=p.querySelector('.check');if(c)toggle(c)}
   const submit=btn(dlg,'确认批量写回');assert(!submit.disabled); await submit.onclick()
   await new Promise(r=>setTimeout(r,240))
   assert(has(ids.tasks,'批量写回已结束 · 已处理 '+n+' / '+n+' 部，未提交 0 部'))
 }
 if(!hash){
  await tabs.children[3].onclick();pick(row('VOD'));await btn(list,'采用').onclick();await btn(dlg,'确认采用').onclick()
  await tabs.children[2].onclick();groups('待写回 8 部');toggle(master);await write(8);groups('已写回 8 部')
  await tabs.children[1].onclick();pick(row('Classic'));pick(row('CN'))
  await btn(bar,'批量采用').onclick();toggle(dlg.querySelector('.check'));await btn(dlg,'确认批量采用').onclick()
  await tabs.children[2].onclick()
 }
 groups('待写回 2 部','已写回 8 部')
 const [pending,done]=list.children
 assert(pending.open&&!done.open)
 assert.equal(done.children[0].tag,'summary')
 pending.open=false;toggle(master)
 assert(has(done.children[0],'已选 8 部')&&has(pending.children[0],'已选 2 部'))
 btn(bar,'仅选待写回').onclick()
 assert(pending.open&&!done.open&&!has(done.children[0],'已选 8 部'))
 done.open=true;assert(pending.open)
 pending.open=false;assert(done.open)
 done.open=false
 const names=cards().map(c=>c.querySelector('.t').textContent);
 assert(names[0].includes('憨豆')&&names[1].includes('新猫')&&names[2].includes('华山'))
 assert(has(list,'上次写回 · 文字成功 40 集，跳过 12 集'))
 assert(has(list,'上次写回 · 文字成功 9 集，跳过 3 集'))
 assert.equal(all(list).filter(e=>e.textContent==='预览写回').length,2)
 assert.equal(all(list).filter(e=>e.textContent==='重新预览写回').length,8)
 toggle(master);await btn(bar,'批量预览写回').onclick();assert(has(dlg,'本次包含 8 部已写回的剧集。请确认是否需要再次写回。'));await btn(dlg,'取消').onclick()
 btn(bar,'仅选待写回').onclick();await write(2);groups('已写回 10 部')
 assert(!list.children[0].open)
 list.children[0].open=true
 const change=cards().find(c=>c.querySelector('.t').textContent.includes('我推的孩子'));pick(change,1)
 await btn(change,'采用').onclick()
 await btn(dlg,'确认采用').onclick()
 groups('待写回 1 部','已写回 9 部')
 assert(list.children.every(g=>g.open))
 ids.q.value='唐顿';ids.q.oninput();await new Promise(r=>setTimeout(r,40))
 groups('已写回 1 部');assert(list.children[0].open)
}
