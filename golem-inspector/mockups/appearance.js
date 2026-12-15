const { markerShapes, swatches, darkMarker, darkOutline } = globalThis.golemInspectorMarkers
document.documentElement.style.setProperty('--dark-outline', darkOutline)
const markerPaths = Object.fromEntries(Object.entries(markerShapes).map(([name,d]) => [name,new Path2D(d)]))
const appearanceKey = 'golem-inspector.mockups.workbench.sample.v1'
const originalStyles = types.map(({color,shape}) => ({color,shape}))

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
