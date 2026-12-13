// The SVG previews and canvas markers share the same outlines and fill rule.
const markerShapes = {
  circle: 'M-10 0a10 10 0 1 0 20 0a10 10 0 1 0-20 0Z',
  square: 'M-7-9H7Q9-9 9-7V7Q9 9 7 9H-7Q-9 9-9 7V-7Q-9-9-7-9Z',
  diamond: 'M0-12 12 0 0 12-12 0Z',
  triangle: 'M0-12 12 9H-12Z',
  hex: 'M-11 0-5.5-9.5H5.5L11 0 5.5 9.5H-5.5Z',
  star: 'M0-12 3.6-4 12-3 5.8 2.8 7.3 11 0 7-7.3 11-5.8 2.8-12-3-3.6-4Z',
  cross: 'M-3-10H3V-3H10V3H3V10H-3V3H-10V-3H-3Z',
  ring: 'M-10 0a10 10 0 1 0 20 0a10 10 0 1 0-20 0ZM-5 0a5 5 0 1 0 10 0a5 5 0 1 0-10 0Z',
  tree: 'M0-12 8 0H5L11 8H2V12H-2V8H-11L-5 0H-8Z',
  shield: 'M0-11 10-7V-1Q10 7 0 12Q-10 7-10-1V-7Z',
  heart: 'M0 11-9 2C-16-6-6-14 0-7C6-14 16-6 9 2Z',
  bolt: 'M1-12H10L3-2H9L-6 12-3 2H-9Z',
  flag: 'M-9-11H10L6-4 10 3H-5V11H-9Z',
  pin: 'M0 12Q-9 2-9-3A9 9 0 0 1 9-3Q9 2 0 12ZM-3.5-3a3.5 3.5 0 1 0 7 0a3.5 3.5 0 1 0-7 0Z',
  arrow: 'M0-12 11 10 0 5-11 10Z',
  burst: 'M0-12 3-5 10-9 5-2 12 0 5 3 10 9 3 5 0 12-3 5-10 9-5 3-12 0-5-2-10-9-3-5Z'
}
const markerPaths = Object.fromEntries(Object.entries(markerShapes).map(([name,d]) => [name,new Path2D(d)]))
const swatches = ['#ff839c','#ff9767','#ffbf69','#ded778','#80c487','#57d6c1','#7dd3e4','#79b6ff','#b29bff','#e599ea','#e5eaf2','#94a4ba']
const appearanceKey = 'golem-inspector.mockups.workbench.sample.v1'
const originalStyles = types.map(({color,shape}) => ({color,shape}))

function darkMarker(color) {
  const rgb = parseInt(color.slice(1),16)
  return 0.21*(rgb>>16) + 0.72*((rgb>>8)&255) + 0.07*(rgb&255) < 82
}

function markerIcon(shape) {
  return `<svg viewBox="-13 -13 26 26" aria-hidden="true"><path fill="currentColor" fill-rule="evenodd" d="${markerShapes[shape]}"/></svg>`
}

function symbol(e, tile=false) {
  const classes = ['symbol',tile?'tile':'',darkMarker(e.color)?'dark-marker':''].join(' ')
  return `<span aria-hidden="true" style="--marker:${e.color}" class="${classes}">${markerIcon(e.shape)}</span>`
}

function restoreAppearance() {
  try {
    const saved = JSON.parse(localStorage.getItem(appearanceKey) || '{}')
    for (const type of types) {
      const item = saved?.[type.name]
      if (item && /^#[0-9a-f]{6}$/i.test(item.color) && Object.hasOwn(markerShapes,item.shape)) {
        type.color = item.color.toLowerCase()
        type.shape = item.shape
      }
    }
  } catch {
    // Local file previews can disable browser storage.
  }
}
restoreAppearance()

function openAppearance(name) {
  const panel = $('appearance')
  const draft = types.map(type => ({...type}))
  const changed = (a,b) => a.color !== b.color || a.shape !== b.shape
  let active = draft.find(t => t.name === name) || draft[0]
  panel.innerHTML = `
    <div class="bar">
      <h2 id="appearance-title">${icon('palette',20)}Type appearance</h2>
      <span class="grow"></span>
      <button class="square" id="close-appearance" aria-label="Close without saving">${icon('close')}</button>
    </div>
    <div class="appearance-body">
      <aside class="type-picker">
        ${searchBox('find-type','Search '+types.length+' types')}
        <div id="appearance-list" role="group" aria-label="Entity types"></div>
      </aside>
      <div class="marker-editor">
        <div class="editor-heading">
          <h2 id="editing-name"></h2>
          <button id="reset-marker" title="Reset this type to its default color and symbol">${icon('refresh',14)}Reset to default</button>
        </div>
        <div class="marker-preview" aria-label="Marker preview">
          <div><div id="plain-marker"></div><small>Map</small></div>
          <div><div id="selected-marker"></div><small>Selected</small></div>
          <div><div id="tile-marker"></div><small>Entity list</small></div>
        </div>
        <div class="color-heading">
          <h3>Color</h3>
          <div class="color-input">
            <input id="pick-color" type="color" aria-label="Choose a custom color" title="Choose a custom color">
            <input id="marker-hex" type="text" aria-label="Hex color" maxlength="7" spellcheck="false" autocomplete="off">
          </div>
        </div>
        <div id="swatches" role="group" aria-label="Preset colors">
          ${swatches.map(color=>`<button data-color="${color}" aria-label="${color}" title="${color}" style="--swatch:${color}">${icon('check',14)}</button>`).join('')}
        </div>
        <div class="shape-heading"><h3>Symbol</h3><span id="shape-name"></span></div>
        <div id="shape-picker" role="group" aria-label="Marker symbols">
          ${Object.keys(markerShapes).map(shape => `<button data-shape="${shape}" title="${shape}" aria-label="${shape}">${markerIcon(shape)}</button>`).join('')}
        </div>
      </div>
    </div>
    <div class="modal-actions">
      <span id="appearance-status" role="status"></span>
      <button id="cancel-appearance" class="outline">Cancel</button>
      <button id="save-appearance" class="primary">Save changes</button>
    </div>`

  const list = $('appearance-list')
  const search = $('find-type')
  const hex = $('marker-hex')
  const picker = $('pick-color')
  const save = $('save-appearance')
  function showTypes() {
    const query = search.value.trim().toLowerCase()
    const matches = draft.filter(t=>t.name.toLowerCase().includes(query))
    list.innerHTML = matches.map(t=>`<button data-tag="${t.tag}" aria-pressed="${active===t}">
      ${symbol(t)}${t.name}<span class="grow"></span>
      ${changed(t,originalStyles[t.tag-1])?'<span class="custom-dot" title="Custom appearance" aria-label="Custom appearance"></span>':''}
    </button>`).join('') || '<p class="empty">No matching types</p>'
  }
  function preview() {
    const {color,shape} = active
    const dirty = draft.filter((t,i)=>changed(t,types[i])).length
    $('editing-name').textContent = active.name
    $('shape-name').textContent = shape
    $('reset-marker').disabled = !changed(active,originalStyles[active.tag-1])
    panel.style.setProperty('--chosen',color)
    $('plain-marker').innerHTML = $('selected-marker').innerHTML = symbol(active)
    $('tile-marker').innerHTML = symbol(active,true)
    picker.value = color
    if (document.activeElement !== hex) hex.value = color.toUpperCase()
    hex.removeAttribute('aria-invalid')
    for (const btn of panel.querySelectorAll('[data-color]')) btn.setAttribute('aria-pressed',btn.dataset.color===color)
    for (const btn of panel.querySelectorAll('[data-shape]')) btn.setAttribute('aria-pressed',btn.dataset.shape===shape)
    save.disabled = !dirty
    $('appearance-status').textContent = dirty ? dirty+(dirty===1?' type changed':' types changed') : 'Applies to all sample targets'
    showTypes()
  }

  search.oninput = showTypes
  search.onkeydown = ev => {
    if (ev.key==='Enter') list.querySelector('button')?.click()
  }
  list.onclick = ev => {
    const btn = ev.target.closest('[data-tag]')
    if (!btn) return
    active = draft[Number(btn.dataset.tag)-1]
    preview()
    list.querySelector('[aria-pressed=true]').focus({preventScroll:true})
  }
  $('swatches').onclick = ev => {
    const btn = ev.target.closest('[data-color]')
    if (btn) { active.color=btn.dataset.color; preview() }
  }
  $('shape-picker').onclick = ev => {
    const btn = ev.target.closest('[data-shape]')
    if (btn) { active.shape=btn.dataset.shape; preview() }
  }
  picker.oninput = () => { active.color=picker.value; preview() }
  hex.oninput = () => {
    const value = hex.value.trim().replace(/^#/,'')
    if (!/^[0-9a-f]{6}$/i.test(value)) {
      hex.setAttribute('aria-invalid','true')
      $('appearance-status').textContent = 'Enter six hex digits'
      save.disabled = true
      return
    }
    active.color = '#'+value.toLowerCase()
    preview()
  }
  hex.onkeydown = ev => { if (ev.key==='Enter') hex.blur() }
  hex.onblur = () => {
    if (!hex.hasAttribute('aria-invalid')) hex.value = active.color.toUpperCase()
  }
  $('reset-marker').onclick = () => {
    Object.assign(active,originalStyles[active.tag-1])
    preview()
  }
  $('close-appearance').onclick = $('cancel-appearance').onclick = () => panel.close()
  save.onclick = () => {
    const overrides = {}
    draft.forEach((item,i)=>{
      const {color,shape} = item
      if (changed(item,originalStyles[i])) overrides[item.name] = {color,shape}
      Object.assign(types[i],{color,shape})
    })
    panel.close()
    refresh()
    try {
      localStorage.setItem(appearanceKey,JSON.stringify(overrides))
      notify('Type appearance saved in this browser')
    } catch {
      notify('Browser storage unavailable. Changes apply to this tab only.')
    }
  }
  preview()
  panel.showModal()
  list.querySelector('[aria-pressed=true]').scrollIntoView({block:'nearest',inline:'nearest'})
}
