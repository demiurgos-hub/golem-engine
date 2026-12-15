function createMap() {
  const canvas = document.getElementById('surface')
  const ctx = canvas.getContext('2d')
  const paper = '#0e141b', ink = '#c8dbed'
  const mono = '11px "Cascadia Mono", Consolas, monospace'
  let w, h, drag, dots = [], selectedPoint
  let zoom = 1, fit = 1, cx = 0, cy = 0
  const hover = document.getElementById('hover')
  function coords(e, t) {
    const p = position(e, t)
    return { a: p.x, b: p[state.plane === 'XZ' ? 'z' : 'y'] }
  }
  function offset() {
    return { x: w / 2, y: h / 2 }
  }
  function project(p) {
    const o = offset()
    return { x: o.x + (p.a - cx) * fit * zoom, y: o.y + (p.b - cy) * fit * zoom }
  }
  function unproject(x, y) {
    const o = offset()
    return { a: (x - o.x) / (fit * zoom) + cx, b: (y - o.y) / (fit * zoom) + cy }
  }
  function reset() {
    const points = results.map(e => coords(e, state.time))
    let x = points.map(p => p.a), y = points.map(p => p.b)
    if (!points.length) { x = [-100, 100]; y = [-78, 78] }
    cx = (Math.min(...x) + Math.max(...x)) / 2
    cy = (Math.min(...y) + Math.max(...y)) / 2
    const spanX = Math.max(32, Math.max(...x) - Math.min(...x))
    const spanY = Math.max(24, Math.max(...y) - Math.min(...y))
    const padX = 84, padY = 130
    fit = Math.max(0.35, Math.min((w - padX) / spanX, (h - padY) / spanY))
    zoom = 1
    draw()
  }
  function focus() {
    if (!current()) return
    const p = coords(current(), state.time)
    cx = p.a
    cy = p.b
    zoom = Math.min(16, Math.max(zoom, 1.65))
    draw()
  }
  function resize() {
    const dpr = window.devicePixelRatio || 1
    w = canvas.clientWidth
    h = canvas.clientHeight
    canvas.width = Math.round(w * dpr)
    canvas.height = Math.round(h * dpr)
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    reset()
  }
  function grid() {
    const s = fit * zoom
    const raw = 74 / s
    const pow = 10 ** Math.floor(Math.log10(raw))
    const step = (raw / pow < 2 ? 2 : raw / pow < 5 ? 5 : 10) * pow
    const gap = step * s
    const o = project({a:0, b:0})
    ctx.font = mono
    ctx.textAlign = 'center'
    ctx.textBaseline = 'middle'
    ctx.fillStyle = ink
    ctx.strokeStyle = ink
    const minor = gap / 5
    ctx.globalAlpha = 0.2
    for (let x = o.x % minor; x < w; x += minor) {
      for (let y = o.y % minor; y < h; y += minor) ctx.fillRect(Math.round(x), Math.round(y), 1.15, 1.15)
    }
    for (let i = Math.floor(-o.x / gap); i * gap + o.x < w; i++) {
      const x = Math.round(i * gap + o.x) + 0.5
      ctx.globalAlpha = i === 0 ? 0.25 : 0.08
      ctx.fillRect(x, 0, 1, h)
      ctx.globalAlpha = 0.65
      if (x > 35 && x < w - 24) ctx.fillText(String(+(i * step).toFixed(2)), x, 15)
    }
    for (let i = Math.floor(-o.y / gap); i * gap + o.y < h; i++) {
      const y = Math.round(i * gap + o.y) + 0.5
      ctx.globalAlpha = i === 0 ? 0.25 : 0.08
      ctx.fillRect(0, y, w, 1)
      ctx.globalAlpha = 0.65
      if (y > 32 && y < h - 26) ctx.fillText(String(+(i * step).toFixed(2)), 17, y)
    }
    ctx.globalAlpha = 1
  }
  function marker(p, active) {
    const {e,x,y} = p
    if (x < -18 || y < -18 || x > w + 18 || y > h + 18) return
    ctx.save()
    ctx.translate(x,y)
    ctx.fillStyle = e.color
    ctx.strokeStyle = paper
    ctx.lineWidth = 1.3
    ctx.lineJoin = 'round'
    const r = active ? 7 : Math.min(5, Math.max(3, fit*zoom*1.9))
    if (active) {
      ctx.beginPath()
      ctx.arc(0, 0, 20, 0, 2 * Math.PI)
      ctx.globalAlpha = 0.18
      ctx.fill()
      ctx.globalAlpha = 1
      ctx.strokeStyle = darkMarker(e.color) ? darkOutline : e.color
      ctx.lineWidth = 1.3
      ctx.stroke()
      ctx.beginPath()
      ctx.arc(0, 0, 12, 0, 2 * Math.PI)
      ctx.fillStyle = paper
      ctx.fill()
      ctx.stroke()
      ctx.fillStyle = e.color
      ctx.strokeStyle = paper
    }
    const path = markerPaths[e.shape]
    ctx.scale(r / 10, r / 10)
    ctx.lineWidth *= 10 / r
    if (darkMarker(e.color)) ctx.strokeStyle = darkOutline
    ctx.stroke(path)
    ctx.fill(path,'evenodd')
    ctx.restore()
  }
  function trail(e) {
    const length = Math.min(state.time - state.start, 28)
    ctx.save()
    ctx.strokeStyle = e.color
    ctx.fillStyle = e.color
    ctx.lineWidth = 2
    for (let i = length; i > 0; i--) {
      const p = project(coords(e, state.time - i))
      const q = project(coords(e, state.time - i + 1))
      ctx.globalAlpha = 1 - i / (length + 4)
      ctx.beginPath()
      ctx.moveTo(p.x,p.y)
      ctx.lineTo(q.x,q.y)
      ctx.stroke()
      if (i % 5 === 0) {
        ctx.beginPath()
        ctx.arc(p.x,p.y,2.5,0,2*Math.PI)
        ctx.fill()
      }
    }
    ctx.restore()
  }
  function label({e,x,y}) {
    const text = e.name + '  #' + e.id
    ctx.font = '600 12px "Segoe UI", sans-serif'
    const width = ctx.measureText(text).width + 22
    const left = Math.min(w - width - 5, Math.max(5, x - width / 2))
    const top = y > 64 ? y - 59 : y + 30
    ctx.fillStyle = '#152029'
    ctx.strokeStyle = e.color
    ctx.beginPath()
    ctx.roundRect(left,top,width,27,6)
    ctx.fill()
    ctx.stroke()
    ctx.textAlign = 'center'
    ctx.textBaseline = 'middle'
    ctx.fillStyle = darkMarker(e.color) ? '#ebeff5' : e.color
    ctx.fillText(text,left + width / 2,top + 13.5)
  }
  function draw() {
    if (!w || !h) return
    ctx.fillStyle = paper
    ctx.fillRect(0,0,w,h)
    if (state.grid) grid()
    dots = results.map(e => ({e, ...project(coords(e,state.time))}))
    selectedPoint = dots.find(p => p.e === current())
    if (state.trail && selectedPoint?.e.actor) trail(selectedPoint.e)
    for (const p of dots) if (p !== selectedPoint) marker(p,false)
    ctx.globalAlpha = 1
    if (selectedPoint) {
      marker(selectedPoint,true)
      if (selectedPoint.x > 0 && selectedPoint.x < w && selectedPoint.y > 0 && selectedPoint.y < h) label(selectedPoint)
    }
    const percent = document.getElementById('percent')
    if (percent) percent.textContent = Math.round(zoom * 100) + '%'
  }
  function magnify(ratio, x = offset().x, y = offset().y) {
    const before = unproject(x,y)
    zoom = Math.min(16, Math.max(0.45, zoom * ratio))
    const after = unproject(x,y)
    cx += before.a - after.a
    cy += before.b - after.b
    draw()
  }
  function pick(x,y) {
    let d = 13, best
    for (const p of dots) {
      const distance = Math.hypot(p.x - x,p.y - y)
      if (distance < d) { d = distance; best = p }
    }
    return best
  }
  canvas.addEventListener('wheel', ev => {
    ev.preventDefault()
    magnify(ev.deltaY > 0 ? 0.87 : 1.15,ev.offsetX,ev.offsetY)
  }, {passive:false})
  canvas.onpointerdown = ev => {
    canvas.setPointerCapture(ev.pointerId)
    drag = {x:ev.offsetX,y:ev.offsetY,cx,cy}
    hover.hidden = true
  }
  canvas.onpointermove = ev => {
    const {offsetX:x,offsetY:y} = ev
    if (drag) {
      const dx = x - drag.x, dy = y - drag.y
      if (Math.hypot(dx,dy) > 4) drag.moving = true
      if (drag.moving) {
        cx = drag.cx - dx / (fit * zoom)
        cy = drag.cy - dy / (fit * zoom)
        draw()
      }
      return
    }
    const point = pick(x,y)
    canvas.style.cursor = point ? 'pointer' : 'grab'
    hover.hidden = !point || point === selectedPoint
    if (point) {
      hover.style.left = Math.max(4, Math.min(x + 13,w - 162)) + 'px'
      hover.style.top = Math.max(4,y - 35) + 'px'
      hover.textContent = point.e.name + ' #' + point.e.id + ' · S' + point.e.space
    }
    const readout = document.getElementById('cursor')
    const p = unproject(x,y)
    if (readout) readout.textContent = 'X ' + p.a.toFixed(1) + '   ' + state.plane[1] + ' ' + p.b.toFixed(1)
  }
  canvas.onpointerleave = () => { hover.hidden = true }
  canvas.onpointercancel = () => { drag = null }
  canvas.onpointerup = ev => {
    if (drag && !drag.moving) {
      const p = pick(ev.offsetX,ev.offsetY)
      if (p) select(p.e.id)
    }
    drag = null
    hover.hidden = true
  }
  new ResizeObserver(resize).observe(canvas)
  return {draw,reset,focus,magnify,resize}
}
