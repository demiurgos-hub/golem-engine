// Workbench sample data. All targets use the same set of types.
const names = [
  'Wanderer', 'Merchant', 'Beacon', 'Wolf', 'OakTree', 'Chest', 'Firefly', 'Waypoint',
  'Alchemist', 'AncientGate', 'AppleTree', 'Archivist', 'AshTree', 'Badger', 'Baker', 'BirchTree',
  'Blacksmith', 'Boar', 'Boulder', 'Bridge', 'Campfire', 'Cart', 'Chapel', 'Chicken',
  'CopperOre', 'Courier', 'Deer', 'Dock', 'Fern', 'Ferry', 'Fisher', 'Fox',
  'Garden', 'Goat', 'Guard', 'Heron', 'Horse', 'Innkeeper', 'IronOre', 'Lantern',
  'MarketStall', 'Miller', 'Mushroom', 'NorthGate', 'Owl', 'PineTree', 'Portal', 'Rabbit',
  'Raven', 'RiverStone', 'Scout', 'Sheep', 'Signpost', 'Stable', 'Watchtower', 'Well'
]
const targets = ['eu-west-dev-01', 'eu-west-dev-02', 'local-sandbox']
const colors = ['#57d6c1','#b29bff','#ffbf69','#ff839c','#80c487','#79b6ff','#ded778','#7dd3e4']
const shapes = ['circle','diamond','triangle','square','tree','hex','cross','ring']
const types = names.map((name, i) => ({
  name, tag: i + 1, shape: shapes[i % 8], color: colors[(i + 3 * Math.floor(i / 8)) % 8]
}))

function sampleWorld(target) {
  let seed = 41 + targets.indexOf(target)
  const random = () => (seed = Math.imul(1664525, seed) + 1013904223 >>> 0) / 4294967296
  const spread = () => (random() + random() + random() - 1.5)
  const clusters = [
    [-71,-43,32,28], [-46,20,29,25], [-19,-26,20,18], [32,14,32,24],
    [63,48,30,30], [73,-36,30,22], [-30,57,38,19], [0,0,85,61]
  ]
  const all = []
  const favoriteTypes = [0,1,2,3,4,0,5,6,7,3,2,0,4,1,5,6]
  for (const [space, count] of [184, 96, 68].entries()) {
    for (let i = 0; i < count; i++) {
      const t = i < 16 ? favoriteTypes[i] : i < 72 ? i - 16 :
        random() < 0.6 ? Math.floor(random() * 8) : Math.floor(random() * types.length)
      const id = 1042 + all.length
      let x, z
      for (let j = 0; j < 20; j++) {
        const [cx, cz, w, h] = clusters[Math.floor(random() * clusters.length)]
        x = cx + spread() * w
        z = cz + spread() * h
        if (Math.abs(x) < 101 && Math.abs(z) < 78 && Math.hypot(x - 6, z + 4) > 14 &&
            !all.some(e => e.space === space && Math.hypot(e.x - x, e.z - z) < 5)) break
      }
      const actor = [0,1,3,6,13,17,25,26,31,34,46,47,50].includes(t)
      const type = types[t]
      all.push({ name: type.name, tag: type.tag, id, space, x, z,
        get color() { return type.color },
        get shape() { return type.shape },
        y: 1 + random() * 15, actor,
        rev: 110 + Math.floor(random() * 600), phase: random() * 6.28, lead: i === 0 })
    }
  }
  return all
}

// Each sample represents one second in a local observation buffer.
function position(e, t) {
  if (e.lead) return {
    x: 7.24 + 42 * Math.sin(t / 41) + 6 * Math.sin(t / 5),
    z: -5.68 + 12 * Math.sin(t / 9) - 22 * Math.sin(t / 55),
    y: 2.4 + Math.sin(t / 6) * 0.4
  }
  if (!e.actor) return e
  const pace = t + 3.8 * Math.sin(t / 4) + 1.8 * Math.sin(t / 1.9)
  return {
    x: e.x + Math.sin(pace / 9 + e.phase) * 5,
    y: e.y + Math.cos(t / 9 + e.phase) * 0.7,
    z: e.z + Math.cos(pace / 7 + e.phase) * 4
  }
}

function fields(e, t) {
  const offset = e.id - 1042
  if (e.name === 'Wanderer') return {
    name: ['Rowan', 'Mira', 'Orin', 'Ida'][offset % 4],
    hp: 82 + (Math.floor(t / 6 + offset) % 8),
    gold: 240 + Math.floor(t / 4) + offset,
    tags: ['exploring', 'friendly'],
    stats: { level: 8, agility: 14, stamina: 21 },
    bag: [{ item: 'Map', count: 1 }, { item: 'Pear', count: 3 }]
  }
  if (e.name === 'Merchant') return {
    shop: 'North market', mood: 'calm', stock: { iron: 11, bread: 32, oil: 7 }
  }
  if (e.name === 'Beacon') return { intensity: 0.85 }
  if (e.actor) return { state: 'Roaming', speed: 1.6, energy: 90 - Math.floor(t / 5) % 20, visible: true }
  return { variant: 1 + e.id % 5, active: true, scale: 1 + (offset % 9) / 10 }
}

function sample(e, t) {
  const p = position(e, t)
  const revision = e.rev + (e.actor ? t + 60 : 0)
  return { id: e.id, type: e.name, tag: e.tag, space: e.space, revision,
    position: { x: +p.x.toFixed(3), y: +p.y.toFixed(3), z: +p.z.toFixed(3) }, fields: fields(e, t) }
}

function changes(e, t) {
  const before = sample(e, t - 1)
  const now = sample(e, t)
  const list = []
  for (const group of ['fields', 'position']) {
    for (const [k, v] of Object.entries(now[group])) {
      const prev = before[group][k]
      if (JSON.stringify(prev) !== JSON.stringify(v)) {
        list.push({ t, key: group + '.' + k, prev, value: v })
      }
    }
  }
  return list
}
