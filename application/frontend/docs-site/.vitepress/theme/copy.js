// VitePress's code copy button says Copied when the browser refused the clipboard; this one reports what happened.
const BUTTON = 'div[class*="language-"] > button.copy'
const SHELLS = ['shellscript', 'shell', 'bash', 'sh', 'zsh']
const timers = new WeakMap()

// The text VitePress copies: the code without its ignored lines, a shell block without its prompts.
export function codeText(button) {
  const clone = button.nextElementSibling?.nextElementSibling?.cloneNode(true)
  if (!clone) return ''
  clone.querySelectorAll('.vp-copy-ignore, .diff.remove').forEach((node) => node.remove())
  clone.innerHTML = clone.innerHTML.replace(/\n+/g, '\n')
  const text = clone.textContent || ''
  const lang = /language-(\w+)/.exec(button.parentElement?.className ?? '')?.[1] ?? ''
  return SHELLS.includes(lang) ? text.replace(/^ *(\$|>) /gm, '').trim() : text
}

// One status region tells assistive tech what the label shows; a repeat gets a no-break space, so it is read again.
export async function copyCode(button, status, clipboard = globalThis.navigator?.clipboard) {
  let ok = true
  try {
    await clipboard.writeText(codeText(button))
  } catch {
    ok = false
  }
  const message = ok ? 'Copied' : 'Copy failed'
  clearTimeout(timers.get(button))
  button.dataset.copied = message
  button.classList.toggle('failed', !ok)
  button.classList.add('copied')
  status.textContent = status.textContent === message ? `${message} ` : message
  const clear = () => {
    button.classList.remove('copied', 'failed')
    status.textContent = ''
  }
  timers.set(button, setTimeout(clear, ok ? 2000 : 8000))
  return ok
}

export function useCopyReport() {
  if (typeof document === 'undefined') return
  const status = Object.assign(document.createElement('p'), { className: 'visually-hidden' })
  status.setAttribute('role', 'status')
  document.body.append(status)
  // Before VitePress's own listener, which would add copied whatever the clipboard did.
  window.addEventListener(
    'click',
    (event) => {
      if (!(event.target instanceof Element) || !event.target.matches(BUTTON)) return
      event.stopPropagation()
      copyCode(event.target, status)
    },
    true,
  )
}
