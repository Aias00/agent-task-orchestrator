'use strict';
const $ = id => document.getElementById(id);
const channels = [
  {id:'x',name:'X',bit:1,media:['cover'],mode:'模拟接口'},
  {id:'douyin',name:'抖音',bit:2,media:['video'],mode:'模拟接口'},
  {id:'red',name:'小红书',bit:4,media:['cover','article'],mode:'手机接力'},
  {id:'wechat',name:'微信朋友圈',bit:8,media:['article'],mode:'手机接力'}
];
const files = {cover:['cover.png','封面'], article:['article.png','长图'], video:['release.mp4','视频']};
const editions = new Map();
let edition, current, tab = 'draft', preview = 'x', chosen = new Set(channels.map(c=>c.id));
let batches = [], activeID, requestID = crypto.randomUUID(), timer, busy = false, clockOffset = 0, phone;
function node(tag, text, cls) {
  const el = document.createElement(tag);
  if (text != null) el.textContent = text;
  if (cls) el.className = cls;
  return el;
}
function btn(text, fn, cls) {
  const b=node('button', text, cls); b.type='button';
  b.onclick=async()=>{try{await fn()}catch(e){notice(e.message)}};return b;
}
function notice(text){$('notice').textContent=text}
async function api(url, method='GET', body, token) {
  const headers={};
  if (body) headers['Content-Type']='application/json';
  if (token) headers.Authorization='Bearer '+token;
  const r=await fetch('api/'+url,{method,headers,body:body?JSON.stringify(body):undefined,cache:'no-store'});
  if (r.headers.get('Date')) clockOffset=Date.parse(r.headers.get('Date'))-Date.now();
  if (!r.ok) throw new Error((await r.text()).trim()||'请求失败');
  if (r.status!==204) return r.json();
}
async function loadEdition(id){
  if(!editions.has(id)){
    const r=await fetch('editions/'+id+'/release.json');
    if(!r.ok)throw new Error('素材暂时无法加载');
    editions.set(id,await r.json());
  }
  return editions.get(id);
}
function mediaURL(id,key){return 'editions/'+id+'/'+files[key][0]}
function media(c,id){
  const frame=node('div',null,'media');
  for(const key of c.media){
    const el=node(key==='video'?'video':'img');
    if(key==='video'){el.controls=true;el.playsInline=true;el.preload='metadata'}
    else{el.alt=files[key][1];if(key==='article')el.className='long'}
    el.src=mediaURL(id,key);frame.append(el);
  }
  return frame;
}
async function copy(text){
  $('copy-backup').hidden=true;
  try {await navigator.clipboard.writeText(text);notice('已复制。')}
  catch {const t=$('copy-backup');t.value=text;t.hidden=false;t.focus();t.select();notice('请复制选中的内容。')}
}
function draft(){
  const choices=$('choices'), tabs=$('previews'), body=$('preview-body');
  choices.replaceChildren();tabs.replaceChildren();body.replaceChildren();
  if(!chosen.has(preview))preview=channels.find(c=>chosen.has(c.id))?.id;
  for(const c of channels){
    const label=node('label',null,'choice'), input=node('input');input.type='checkbox';input.checked=chosen.has(c.id);input.disabled=busy;
    input.onchange=()=>{input.checked?chosen.add(c.id):chosen.delete(c.id);requestID=crypto.randomUUID();draft();$('choices').querySelectorAll('input')[channels.indexOf(c)].focus()};
    const name=node('span',c.name);name.append(node('small','示例账号 · ATO'));
    label.append(input,name,node('span',c.mode,'mode'));choices.append(label);
    if(!chosen.has(c.id))continue;
    const t=btn(c.name,()=>{preview=c.id;draft()},preview===c.id?'active':'');t.setAttribute('aria-pressed',String(preview===c.id));tabs.append(t);
    if(preview===c.id)body.append(media(c,edition),node('p',current.copy,'post'),node('p',current.url,'post-url'));
  }
  if(!chosen.size)body.append(node('p','选择一个渠道以预览素材。','muted'));
  $('summary').textContent='已选 '+chosen.size+' 个渠道';
  $('publish').disabled=!chosen.size||busy;
}
function switchTab(target){
  tab=target;$('draft').hidden=target!=='draft';$('history').hidden=target!=='history';
  $('draft-tab').classList.toggle('active',target==='draft');$('batch-tab').classList.toggle('active',target==='history');
  if(target==='history')refresh().catch(e=>notice(e.message));else draft();
}
function state(b,c){
  if(b.Confirmed&c.bit)return ['手动确认（演练）','done'];
  if(c.bit>=4)return ['待手机确认','wait'];
  const age=(Date.now()+clockOffset)/1000-b.Created;
  if(age<2)return ['模拟提交中',''];
  if(c.id==='douyin'&&age<12)return ['模拟审核中','wait'];
  return ['模拟已发布','done'];
}
function date(t){return new Date(t*1000).toLocaleString('zh-CN',{hour12:false})}
function stamp(b){return '批次 '+b.ID.slice(0,8)}
let lastDetail='',lastList='';
function renderHistory(){
  if(!batches.some(b=>b.ID===activeID))activeID=batches[0]?.ID;
  const key=batches.map(b=>b.ID).join('/')+activeID;
  if(key!==lastList){
    lastList=key;const list=$('batch-list');list.replaceChildren();
    for(const b of batches){
      const item=btn(stamp(b),()=>{activeID=b.ID;renderHistory()},'batch'+(activeID===b.ID?' active':''));
      item.append(node('small',date(b.Created)));list.append(item);
    }
    if(!batches.length)list.append(node('p','还没有批次。','muted'));
  }
  const detail=$('detail'), b=batches.find(v=>v.ID===activeID);
  if(!b){lastDetail='';detail.replaceChildren(node('h2','批次详情'),node('p','创建模拟发布后，可在这里跟踪各渠道。','muted'));return}
  const selected=channels.filter(c=>b.Selected&c.bit);
  const timedOut=(Date.now()+clockOffset)/1000>b.Created+86400;
  const sig=b.ID+selected.map(c=>state(b,c)[0]).join('/')+timedOut;
  if(sig===lastDetail)return;lastDetail=sig;
  detail.replaceChildren(node('h2',stamp(b)),node('p',date(b.Created)+' · ATO v2.6.0 · 素材 '+b.Edition.slice(0,8),'muted'));
  for(const c of selected){
    const row=node('div',null,'row'), name=node('b',c.name), [label,style]=state(b,c);
    name.append(node('small',c.mode));row.append(name,node('span',label,'state '+style));detail.append(row);
  }
  if(selected.some(c=>c.bit>=4 && !(b.Confirmed&c.bit))){
    if(timedOut){detail.append(node('p','本次手机接力已到期。','muted'));return}
    const relay=node('div',null,'relay'), qr=node('img');qr.className='qr';qr.alt='扫描此码领取本批次的手机接力';qr.src='api/batches/'+b.ID+'/relay/qr';
    const desc=node('div');desc.append(node('h3','手机接力'),node('p','扫码处理本批次待确认项，有效期 24 小时。','muted'));
    const actions=node('div',null,'kit-bar');
    const link=async()=> (await api('batches/'+b.ID+'/relay/link')).url;
    actions.append(btn('复制接力链接',async()=>copy(await link())),btn('在本机体验',async()=>{location.href=await link();location.reload()}));
    desc.append(actions);relay.append(qr,desc);detail.append(relay);
  }
}
async function refresh(){const rows=await api('batches');batches=rows;if(tab==='history')renderHistory()}
$('publish').onclick=async()=>{
  if(busy||!chosen.size)return;busy=true;draft();notice('');
  try {
    const b=await api('batches','POST',{Request:requestID,Edition:edition,Channels:[...chosen]});
    activeID=b.ID;requestID=crypto.randomUUID();switchTab('history');notice('已创建模拟批次。');
  }catch(e){notice(e.message)}finally{busy=false;draft()}
};
$('refresh').onclick=()=>refresh().catch(e=>notice(e.message));
$('draft-tab').onclick=()=>switchTab('draft');$('batch-tab').onclick=()=>switchTab('history');
async function phoneView(){
  const b=await api('phone/'+phone.id,'GET',null,phone.key);
  const release=await loadEdition(b.Edition), panel=$('phone-body');panel.replaceChildren(node('p',stamp(b)+' · '+date(b.Created),'spaced'));
  for(const c of channels.filter(c=>b.Selected&c.bit)){
    const card=node('section',null,'panel phone-kit'),done=Boolean(b.Confirmed&c.bit);
    card.append(node('h2',c.name),node('p',done?'已手动确认（演练）':'待手机确认','muted'),media(c,b.Edition),node('p',release.copy,'post'));
    const actions=node('div',null,'kit-bar');
    for(const key of c.media){const a=node('a','保存'+files[key][1],'download');a.href=mediaURL(b.Edition,key);a.download=files[key][0];actions.append(a)}
    actions.append(btn('复制文案',()=>copy(release.copy+'\n\n'+release.url)));
    if(!done)actions.append(btn('确认已完成演练',async()=>{await api('phone/'+phone.id,'POST',{Channel:c.id},phone.key);await phoneView();notice('已记录手动确认，电脑端将同步更新。')},'primary'));
    card.append(actions);panel.append(card);
  }
  panel.append(btn('返回试用台',()=>{location.replace(location.pathname)}));
}
async function start(){
  const hash=new URLSearchParams(location.hash.slice(1));
  const handoff=hash.get('handoff')||history.state?.handoff;
  if(location.hash)history.replaceState(handoff?{handoff}:null,'',location.pathname);
  if(handoff){
    const dot=handoff.indexOf('.');phone={id:handoff.slice(0,dot),key:handoff.slice(dot+1)};
    await phoneView();$('gate').hidden=true;$('phone').hidden=false;return;
  }
  const config=await api('console');edition=config.edition;current=await loadEdition(edition);
  $('gate').hidden=true;$('console').hidden=false;switchTab('draft');
  timer=setInterval(()=>{if(tab==='history'&&!document.hidden)refresh().catch(e=>notice(e.message))},2800);
}
start().catch(e=>{$('gate-message').textContent=e.message;$('gate-back').hidden=false});
