const $ = id => document.getElementById(id)
const icons = {
  down: 'm6 9 6 6 6-6', right: 'm9 6 6 6-6 6', up: 'm6 15 6-6 6 6',
  close: 'M6 6l12 12M6 18 18 6', plus: 'M5 12h14M12 5v14', minus:'M5 12h14',
  search: 'M18 10.5a7.5 7.5 0 1 1-15 0 7.5 7.5 0 0 1 15 0ZM16 16l5 5',
  filter: 'M3 5h18l-7 8v5l-4 2v-7Z',
  star: 'm12 2.8 2.9 6 6.7.9-4.9 4.7 1.2 6.6-5.9-3.1L6.1 21l1.2-6.6-4.9-4.7 6.7-.9Z',
  layers:'m12 3 10 5-10 5L2 8ZM2 12l10 5 10-5M2 16l10 5 10-5',
  server:'M3 4h18v6H3zM3 14h18v6H3zM6 7h.5M6 17h.5M10 7h.5M10 17h.5',
  map:'m2 6 7-3 6 3 7-3v15l-7 3-6-3-7 3ZM9 3v15m6-12v15',
  fit:'M4 9V4h5m6 0h5v5m0 6v5h-5m-6 0H4v-5',
  focus:'M19 12a7 7 0 1 1-14 0 7 7 0 0 1 14 0ZM12 2v5m0 10v5M2 12h5m10 0h5',
  more:'M5 12h.02M12 12h.02M19 12h.02', copy:'M8 8h12v13H8zM4 16V3h12',
  pause:'M7 5v14M17 5v14', play:'M6 4v16l13-8Z',
  refresh:'M20 5v6h-6M4 19v-6h6M5 8a8 8 0 0 1 15 3M4 13a8 8 0 0 0 15 3',
  pulse:'M2 12h5l3-9 4 18 3-9h5',
  history:'M3 5v6h6M3 11a9 9 0 1 1 2 7M12 7v5l3 2',
  log:'m4 6 6 6-6 6m9 0h7',
  grid:'M4 4h16v16H4zm0 8h16M12 4v16', check:'m4 12 5 5L20 6',
  route:'M5 17a2.5 2.5 0 1 1 0 5 2.5 2.5 0 0 1 0-5ZM19 2a2.5 2.5 0 1 1 0 5 2.5 2.5 0 0 1 0-5ZM7.5 19.5h8a3.75 3.75 0 1 0 0-7.5h-7a3.75 3.75 0 1 1 0-7.5h8',
  palette:'M12 3a9 9 0 1 0 0 18h1a2 2 0 0 0 1.5-3.4A2.2 2.2 0 0 1 16 14h2a3 3 0 0 0 3-3c0-4.4-4.1-8-9-8ZM7 11h.5m2-4h.5m4.5 0h.5m2 3h.5M7 15h.5',
  keyboard:'M2 5h20v14H2zm4 4h.3m3.7 0h.3m3.7 0h.3m3.7 0h.3M7 12h.3m4.7 0h.3m4.7 0h.3M8 15h8',
  arrow:'M4 12h16m-6-6 6 6-6 6',
  sort:'M8 20V4m-4 4 4-4 4 4m4-4v16m-4-4 4 4 4-4'
}
const icon = (name, size=16) => `<svg aria-hidden="true" class="i i-${name}" width="${size}" height="${size}" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="${name==='more'?4:name==='pause'?3:1.75}" stroke-linecap="round" stroke-linejoin="round"><path d="${icons[name]}"/></svg>`
const logo = '<img src="../public/golem-logo.png" width="32" height="32" alt="Golem Engine">'
function button(action, glyph, hint, text='', cls='') {
  return `<button type="button" class="${text?'':'square '}${cls}" data-do="${action}" title="${hint}" aria-label="${hint}">${glyph?icon(glyph):''}${text}</button>`
}
const esc = s => String(s).replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('"','&quot;')
const clock = t => new Date(45296000 + t * 1000).toISOString().slice(11,19)
const state = {
  target:targets[0], space:0, types:new Set(), q:'', stars:new Set([1043,1049,1057]),
  starred:false, id:1042, plane:'XZ', grid:true, trail:true, tab:'fields',
  time:0, start:-59, end:0, paused:false, sort:'id', desc:false, closed:new Set()
}
let world = sampleWorld(state.target)
let results = [], map, popup, toastTimer
const current = () => results.find(e => e.id === state.id)
const matchesSpace = e => state.space === 'all' || state.space === e.space
const matchesQuery = (e,q) => q.startsWith('#') ? String(e.id) === q.slice(1) :
  e.name.toLowerCase().includes(q.toLowerCase()) || String(e.id).includes(q)
const inView = e => matchesSpace(e) && (!state.starred || state.stars.has(e.id))
function filter() {
  results = world.filter(e => inView(e) && (!state.types.size || state.types.has(e.name)) && matchesQuery(e,state.q.trim()))
  const key = e => {
    if (state.sort === 'revision') return sample(e,state.time).revision
    return e[state.sort]
  }
  results.sort((a,b) => {
    const x = key(a), y = key(b)
    return (state.desc ? -1 : 1) * (x < y ? -1 : x > y ? 1 : a.id - b.id)
  })
  if (!current()) state.id = results[0]?.id
}
function notify(text) {
  $('toast').textContent = text
  $('toast').classList.add('visible')
  clearTimeout(toastTimer)
  toastTimer = setTimeout(() => $('toast').classList.remove('visible'), 3600)
}
function searchBox(id, placeholder, value='', shortcut=false) {
  return `<label class="search">${icon('search')}<input id="${id}" type="search" autocomplete="off" placeholder="${placeholder}" aria-label="${placeholder}" value="${esc(value)}">${shortcut?'<kbd>/</kbd>':''}</label>`
}
function header() {
  $('top').innerHTML = `<div class="brand">${logo}<span>Golem <b>Inspector</b></span></div>
    <div class="divider"></div>
    ${button('target','server','Switch sample target',state.target+icon('down',13),'target')}
    <span id="live"></span>
    <div class="grow"></div>
    <span class="telemetry">${icon('pulse',18)} 20 Hz</span>
    <div id="pause"></div>
    ${button('resync','refresh','Resync sample view','','outline')}
    ${button('appearance','palette','Type appearance','<span>Type appearance</span>','outline')}
    ${button('help','keyboard','Keyboard shortcuts','','subtle')}`
  status()
}
function status() {
  $('live').innerHTML = `<span class="lamp ${state.paused?'held':''}">${state.paused?'Paused':'Live'}</span>`
  if ($('pause')) $('pause').innerHTML = button('pause',state.paused?'play':'pause',state.paused?'Resume sample stream':'Pause view',`<span>${state.paused?'Resume':'Pause'}</span>`,'outline')
  $('status').innerHTML = `<span>Workbench</span>
    <span class="mock">Sample data</span>
    <span class="stat"><i></i>Hub connected</span><span class="stat">RTT <b>18 ms</b></span>
    <span class="stat">Seq <b id="seq">${seq()}</b></span><span class="stat">2 viewers</span>
    <div class="grow"></div>
    <span>${results.length} / ${world.length} entities</span>
    ${button('log','log','Open protocol log','<span>Protocol log</span>','subtle')}`
}
const seq = () => (248600 + state.time * 20).toLocaleString('en-US')
function filterControls() {
  const num = state.types.size
  const space = state.space === 'all' ? 'All spaces' : 'Space ' + state.space
  return `<div class="filters">
    ${button('types','filter','Filter entity types',`Types <span class="badge">${num||types.length}</span>${icon('down',13)}`, 'outline type-button '+(num?'active':''))}
    ${button('spaces','layers','Filter spaces',space+icon('down',13),'outline')}
  </div>`
}
function browserHeader() {
  $('browse-head').innerHTML = `<div class="bar"><h2>Entities <span class="badge" id="count"></span></h2>
      <div class="grow"></div>${button('stars','star','Toggle starred only','',state.starred?'favorite':'subtle')}${button('sort','sort','Sort entities','','subtle')}</div>
    ${searchBox('query','Search type or #ID',state.q,true)}${filterControls()}`
}
function typeList() {
  const q = $('facet').value.toLowerCase().trim()
  const counts = {}
  for (const e of world) if (inView(e)) counts[e.name] = (counts[e.name] || 0) + 1
  const selectedOnly = $('type-count')?.classList.contains('active') && state.types.size
  const sorted = types.filter(t=>(!selectedOnly || state.types.has(t.name)) && t.name.toLowerCase().includes(q))
    .sort((a,b)=>(counts[b.name]||0)-(counts[a.name]||0) || a.name.localeCompare(b.name))
  const addMatches = q && sorted.length > 1 && sorted.some(t=>!state.types.has(t.name))
  $('type-list').innerHTML = sorted.map(t => {
    const active = state.types.has(t.name)
    const n = counts[t.name] || 0
    return `<button class="choice ${active?'checked':''}" data-do="type-${t.name}" aria-pressed="${active}">
      <span class="check">${icon('check',12)}</span>${symbol(t)}${t.name}
      <span class="grow"></span><small>${n}</small></button>`
  }).join('') || '<p class="empty">No matching types</p>'
  if (addMatches) $('type-list').insertAdjacentHTML('afterbegin',
    button('type-matches','plus','Include all matching types','Select all '+sorted.length+' matches','link'))
  if ($('type-count')) {
    $('type-count').textContent = state.types.size ? state.types.size+' selected' : 'All types'
    $('type-count').disabled = !state.types.size
    if (!state.types.size) $('type-count').classList.remove('active')
  }
}
function star(e) {
  const on = state.stars.has(e.id)
  return button('star-'+e.id, 'star', (on?'Unstar':'Star')+' '+e.name+' #'+e.id,'',on?'favorite':'subtle')
}
function row(e) {
  const active = state.id === e.id
  const data = `data-id="${e.id}" data-do="select-${e.id}"`
  return `<button ${data} class="row ${active?'selected':''}">${symbol(e,true)}
    <span class="row-name">${e.name} <small>#${e.id}</small></span>
    <span class="grow"></span>${state.stars.has(e.id)?'<span class="favorite">'+icon('star',13)+'</span>':''}
    <span class="space-tag">S${e.space}</span></button>`
}
function rows() {
  $('count').textContent = results.length
  $('rows').innerHTML = results.map(row).join('') ||
    `<div class="empty">No matching entities${button('reset','refresh','Reset filters','Reset filters','outline')}</div>`
}

function mapControls() {
  const plane = `<div class="planes">${['XZ','XY'].map(p=>button('plane-'+p,'','View '+p+' plane',p,state.plane===p?'on':'')).join('')}</div>`
  const tools = button('grid','grid','Toggle grid','',state.grid?'active':'') + button('fit','fit','Fit entities to view','Fit')
  const trail = button('trail','route','Toggle selected entity trail','Motion trail',state.trail?'active':'')
  $('map-head').innerHTML = `<h2>${icon('map',17)} World map</h2><div class="grow"></div>
      ${plane}<div class="divider"></div>${tools}`
  const zoom = `<div class="zoom float-bar">${button('out','minus','Zoom out')}<span id="percent"></span>${button('in','plus','Zoom in')}</div>`
  $('map-tools').innerHTML = `
    <div class="hud"><div class="float-bar">${trail}</div><span id="cursor">X — &nbsp; ${state.plane[1]} —</span></div>
    ${zoom}`
}
function section(name, body) {
  const closed = state.closed.has(name)
  return `<section class="section ${closed?'closed':''}">
    <button class="section-title" data-do="fold-${name}" aria-expanded="${!closed}">${icon(closed?'right':'down',14)}${name}</button>
    ${closed?'':body}</section>`
}
function pair(label,value,cls='') {
  return `<div class="pair ${cls}"><span>${label}</span><b>${value}</b></div>`
}
function field(key, value, path='') {
  if (value !== null && typeof value === 'object') {
    const name = path + key
    const open = state.closed.has('open.' + name)
    const entries = Object.entries(value)
    return `<div class="branch"><button data-do="fold-open.${name}" aria-expanded="${open}">${icon(open?'down':'right',13)}${key}
      <span class="grow"></span><small>${Array.isArray(value)?'['+entries.length+']':'{'+entries.length+'}'}</small></button>
      ${open?'<div>'+entries.map(([k,v])=>field(k,v,name+'.')).join('')+'</div>':''}</div>`
  }
  return pair(key,typeof value==='string'?'"'+esc(value)+'"':value,typeof value)
}
function detail() {
  const e = current()
  if (!e) {
    $('detail').innerHTML = `<div class="empty">${icon('box',26)}No entity selected${button('reset','refresh','Reset filters','Reset filters','outline')}</div>`
    return
  }
  const data = sample(e,state.time)
  const tabs = `<div class="tabs">${button('fields','','Show properties','Properties',state.tab==='fields'?'on':'')}
    ${button('changes','history','Show recent changes','Changes',state.tab==='changes'?'on':'')}</div>`
  const heading = `<div class="identity"><button class="edit-marker" data-do="appearance" title="Edit ${e.name} appearance" aria-label="Edit ${e.name} appearance">${symbol(e,true)}</button><div><h2>${e.name}</h2><div class="id">#${e.id} ${button('copy','copy','Copy entity ID')}</div></div>
    <div class="grow"></div>${star(e)}${button('focus','focus','Center on map')}${button('actions','more','Entity actions')}</div>`
  const xyz = `<div class="xyz">${Object.entries(data.position).map(([k,v])=>`<div><span>${k.toUpperCase()}</span><b>${v.toFixed(2)}</b></div>`).join('')}</div>`
  const props = section('Identity',pair('Space','Space '+e.space)+pair('Type tag',e.tag)+pair('Revision',data.revision)) +
    section('Position',xyz) + section('Fields',Object.entries(data.fields).map(([k,v])=>field(k,v)).join(''))
  let diff = ''
  if (state.tab === 'changes') {
    const list = []
    for (let t = state.time; t > state.start && list.length<21; t--) list.push(...changes(e,t))
    let time
    for (const c of list) {
      if (c.t !== time) {
        time = c.t
        diff += '<h4>'+clock(c.t)+'</h4>'
      }
      diff += `<div class="delta"><span>${c.key}</span><s>${c.prev}</s>${icon('arrow',13)}<b>${c.value}</b></div>`
    }
    if (!diff) diff = '<p class="empty">No changes in this window</p>'
  }
  const oldScroll = $('detail').querySelector('.detail-scroll')?.scrollTop || 0
  $('detail').innerHTML = `<div class="bar"><h2>Inspector</h2>
    <div class="grow"></div>${button('json','copy','Copy state as JSON','Copy JSON','subtle')}</div>
    ${heading}${tabs}<div class="detail-scroll">${state.tab==='fields'?props:diff}</div>`
  $('detail').querySelector('.detail-scroll').scrollTop = oldScroll
}

function refresh(resetMap=false) {
  filter()
  rows()
  detail()
  status()
  if (map) resetMap ? map.reset() : map.draw()
}
function render() {
  header()
  browserHeader()
  mapControls()
  refresh(true)
}
function select(id) {
  state.id = id
  closePopup()
  refresh()
  const row = document.querySelector('[data-id="'+id+'"]')
  if (row) row.scrollIntoView({block:'nearest'})
}
function resetFilters() {
  state.types.clear()
  state.starred = false
  state.q = ''
  state.space = 'all'
}
function closePopup() {
  popup?.remove()
  popup = null
}
function openPopup(anchor,html,cls='') {
  closePopup()
  popup = document.createElement('div')
  popup.className = 'popup ' + cls
  popup.innerHTML = html
  document.body.append(popup)
  const box = anchor.getBoundingClientRect()
  const {offsetWidth:w,offsetHeight:h} = popup
  const top = box.bottom + 6 + h <= innerHeight ? box.bottom+6 :
    box.top - h >= 12 ? box.top-6-h : Math.max(8,innerHeight-h-10)
  popup.style.top = top + 'px'
  popup.style.left = Math.max(8,Math.min(box.left,innerWidth-w-8)) + 'px'
  const initial = popup.querySelector('input') || popup.querySelector('button')
  initial?.focus()
}
function dialog(title,content,foot='') {
  closePopup()
  $('modal').innerHTML = `<div class="bar"><h2>${title}</h2><span class="grow"></span>${button('dismiss','close','Close dialog')}</div>
    <div class="modal-body">${content}</div>${foot?'<div class="modal-actions">'+foot+'</div>':''}`
  $('modal').showModal()
}
async function copy(data) {
  try {
    await navigator.clipboard.writeText(data)
    notify('Copied to clipboard')
  } catch {
    dialog('Copy selection','<textarea readonly>'+esc(data)+'</textarea>')
    $('modal').querySelector('textarea').select()
  }
}
function menu(anchor,items) {
  openPopup(anchor,items.map(([action,text,glyph,cls=''])=>button(action,glyph,text,text,cls)).join(''),'menu')
}
function typesPopup(anchor) {
  openPopup(anchor,`<div class="bar"><h3>Entity types</h3><span class="grow"></span><button id="type-count" data-do="type-selected" title="Toggle selected types only"></button></div>
    ${searchBox('facet','Search '+types.length+' types')}
    <div id="type-list"></div><div class="type-end">${button('clear-types','','Clear type filter','Clear','link')}
      ${button('appearance','palette','Type appearance','Appearance')}
      <span class="grow"></span>${button('done','','Close type filter','Done','primary')}</div>`,'types-popup')
  typeList()
}
function toggle(set, key) {
  if (set.has(key)) set.delete(key)
  else set.add(key)
}
function handle(action, anchor) {
  if (action==='type-selected') {
    anchor.classList.toggle('active')
    $('facet').value=''
    typeList()
    return
  }
  if (action !== 'clear-types' && !action.startsWith('type-')) closePopup()
  const e = current()
  const arg = action.slice(action.indexOf('-') + 1)
  if (action.startsWith('select-')) return select(Number(arg))
  if (action.startsWith('star-')) {
    toggle(state.stars,Number(arg))
    refresh()
    return
  }
  if (action.startsWith('type-') || action==='clear-types') {
    if (action==='clear-types') {
      state.types.clear()
      $('facet').value = ''
    } else if (action==='type-matches') {
      for (const option of $('type-list').querySelectorAll('.choice')) state.types.add(option.dataset.do.slice(5))
    } else toggle(state.types,arg)
    const scroll = $('type-list').scrollTop
    refresh(true)
    document.querySelector('.filters').outerHTML = filterControls()
    typeList()
    $('type-list').scrollTop = scroll
    if (anchor?.matches(':focus') || action.startsWith('type-')) document.querySelector('[data-do="'+action+'"]')?.focus({preventScroll:true})
    if ($('rows')) $('rows').scrollTop=0
    return
  }
  if (action.startsWith('fold-')) {
    toggle(state.closed,arg)
    detail()
    return
  }
  if (action.startsWith('plane-')) {
    state.plane=arg
    mapControls()
    map.reset()
    return
  }
  if (action.startsWith('space-')) {
    state.space = arg === 'all' ? arg : Number(arg)
    render()
    return
  }
  if (action.startsWith('sort-')) {
    state.desc = state.sort === arg && !state.desc
    state.sort = arg
    browserHeader()
    refresh()
    $('rows').scrollTop=0
    return
  }
  if (action.startsWith('target-')) {
    state.target = arg
    state.stars.clear()
    resetFilters()
    state.space=0
    state.id=1042
    state.time=state.end=0
    state.start=-59
    state.paused=false
    world=sampleWorld(arg)
    render()
    return
  }
  switch (action) {
    case 'target': menu(anchor,targets.map(t=>['target-'+t,t,t===state.target?'check':'server']));break
    case 'spaces': menu(anchor,['all',...new Set(world.map(r=>r.space))].map(s=>['space-'+s,s==='all'?'All spaces':'Space '+s,s===state.space?'check':'layers']));break
    case 'types': typesPopup(anchor);break
    case 'appearance': openAppearance(e?.name);break
    case 'sort': menu(anchor,[['sort-name','Type','box'],['sort-id','Entity ID','list'],['sort-revision','Revision','history']]);break
    case 'stars':
      state.starred=!state.starred
      browserHeader()
      refresh(true)
      break
    case 'reset': resetFilters();render();break
    case 'grid': case 'trail':
      state[action]=!state[action]
      mapControls()
      map.draw()
      break
    case 'fit': map.reset();break
    case 'in': map.magnify(1.25);break
    case 'out': map.magnify(0.8);break
    case 'focus': map.focus();break
    case 'copy': copy(String(e.id));break
    case 'json': copy(JSON.stringify(sample(e,state.time),null,2));break
    case 'fields': case 'changes':
      state.tab=action
      detail()
      $('detail').querySelector('.detail-scroll').scrollTop=0
      break
    case 'actions':
      menu(anchor,[['json','Copy JSON','copy'],['isolate','Isolate type','filter'],['appearance','Type appearance','palette']])
      break
    case 'isolate': state.types=new Set([e.name]);render();break
    case 'dismiss': $('modal').close();break
    case 'resync':
      world=sampleWorld(state.target)
      state.time=state.end
      render()
      notify('Sample snapshot restored')
      break
    case 'pause': state.paused=!state.paused; refresh();break
    case 'log':
      dialog('Protocol log',`<p>Sample frames from ${state.target}</p>`+Array.from({length:8},(_,i)=>
        pair(clock(state.time-i),'← Batch &nbsp; #'+(248600+(state.time-i)*20))).join(''))
      break
    case 'help':
      dialog('Keyboard shortcuts',pair('Search entities','/')+pair('Find types','T')+pair('Pause or resume view','Space')+
        pair('Center selected entity','F')+pair('Close menu','Esc')+
        '<p class="note">This concept uses sample data. Type appearance is saved in this browser.</p>')
      break
  }
}
document.addEventListener('click',ev=>{
  const button = ev.target.closest('[data-do]')
  if (button) handle(button.dataset.do,button)
  else if (!popup?.contains(ev.target)) closePopup()
})
document.addEventListener('input',ev=>{
  if (ev.target.id==='query') {
    state.q=ev.target.value
    refresh(true)
    if ($('rows')) $('rows').scrollTop=0
  }
  if (ev.target.id==='facet') {
    typeList()
    $('type-list').scrollTop=0
  }
})
document.addEventListener('keydown',ev=>{
  if (document.querySelector('dialog[open]') || ev.ctrlKey || ev.metaKey || ev.altKey) return
  if (ev.key==='Escape') {
    closePopup()
    ev.target.blur()
    map.draw()
    return
  }
  if (ev.target.tagName==='INPUT') {
    if (ev.key==='Enter' && ev.target.id==='query' && results.length) {
      select(results[0].id)
    }
    if (ev.key==='Enter' && ev.target.id==='facet') $('type-list').querySelector('button')?.click()
    return
  }
  switch (ev.key.toLowerCase()) {
    case '/': ev.preventDefault(); closePopup(); $('query').focus(); break
    case 't':
      ev.preventDefault()
      document.querySelector('[data-do=types]').click()
      break
    case 'f': map.focus();break
    case ' ': if (ev.target.tagName!=='BUTTON') {ev.preventDefault();handle('pause')} break
  }
})
render()
map=createMap()
map.resize()
if (window.self === window.top) setInterval(()=>{
  if (state.paused || document.querySelector('dialog[open]') || popup || document.hidden) return
  if (state.time===state.end) { state.start++;state.end++ }
  state.time++
  $('seq').textContent=seq()
  if (!$('detail').matches(':focus-within,:active')) detail()
  map.draw()
},1000)
