// Keyboard shortcuts. A shortcut is a key ("?"), a chord ("mod+k", where mod is Cmd on a Mac and Ctrl
// elsewhere) or a two-key sequence ("g f"). Pages register theirs while mounted, and the help sheet lists
// whatever is registered, grouped.

import { reactive, onMounted, onUnmounted } from 'vue'

export const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent)
export const registry = reactive([])

let pending = ''
let pendingTimer = 0

function typing(e) {
  const t = e.target
  return t instanceof HTMLElement && (t.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(t.tagName))
}

function keyName(e) {
  const k = e.key.length === 1 ? e.key.toLowerCase() : e.key
  return { ArrowLeft: 'left', ArrowRight: 'right', ArrowUp: 'up', ArrowDown: 'down', Escape: 'esc' }[k] ?? k
}

function onKey(e) {
  const mod = isMac ? e.metaKey : e.ctrlKey
  const name = keyName(e)
  if (mod) {
    const s = registry.find((r) => r.keys === `mod+${name}`)
    if (s) {
      e.preventDefault()
      s.run(e)
    }
    return
  }
  if (e.metaKey || e.ctrlKey || e.altKey || typing(e)) return
  if (document.querySelector('dialog[open]')) return
  const seq = pending ? `${pending} ${name}` : name
  const exact = registry.find((r) => r.keys === seq)
  if (exact) {
    e.preventDefault()
    pending = ''
    exact.run(e)
    return
  }
  if (!pending && registry.some((r) => r.keys.startsWith(name + ' '))) {
    pending = name
    clearTimeout(pendingTimer)
    pendingTimer = setTimeout(() => (pending = ''), 1200)
    return
  }
  pending = ''
}
window.addEventListener('keydown', onKey)

// addShortcuts registers until the returned function is called.
export function addShortcuts(list) {
  const items = list.map((s) => ({ group: 'General', ...s }))
  registry.push(...items)
  return () => {
    for (const it of items) {
      const i = registry.indexOf(it)
      if (i >= 0) registry.splice(i, 1)
    }
  }
}

// useShortcuts registers for the life of the component.
export function useShortcuts(list) {
  let off
  onMounted(() => (off = addShortcuts(list)))
  onUnmounted(() => off?.())
}

// display renders keys for the help sheet: ["⌘", "K"] or ["g", "f"].
export function display(keys) {
  const chord = keys.startsWith('mod+')
  return keys.split(/[ +]/).map((k) => ({ mod: isMac ? '⌘' : 'Ctrl', left: '←', right: '→', up: '↑', down: '↓', esc: 'Esc' })[k] ?? (chord ? k.toUpperCase() : k))
}
