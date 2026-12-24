// Model output is data. Only these Markdown constructs can create elements.
const inlineTokens = /`([^`]+)`|(!?)\[([^\]]{0,512})\]\(([^)]{1,2048})\)|\*\*([^*]+)\*\*|__([^_]+)__|\*([^*]+)\*|_([^_]+)_/g
const heading = /^(#{1,6})\s+(.+)$/
const item = /^([-+*]|\d{1,9}[.)])\s+(.+)$/

function linkTarget(raw) {
  if (!/^https?:\/\/[^/]/i.test(raw) || /[\s\\\uFFFD]|%(?:0[0-9a-f]|1[0-9a-f]|7f)/i.test(raw)) return
  try {
    const url = new URL(raw)
    if (!url.username && !url.password) return url.href
  } catch { /* Malformed destinations render only their labels. */ }
}

function child(parent, tag) {
  const node = parent.ownerDocument.createElement(tag)
  parent.append(node)
  return node
}

function inline(parent, text) {
  let offset = 0
  for (const match of text.matchAll(inlineTokens)) {
    const [source, code, image, label, url, strong, bold, em, italic] = match
    if (match.index > offset) parent.append(text.slice(offset, match.index))
    if (code) child(parent, 'code').textContent = code
    else if (url) {
      const href = !image && label && linkTarget(url)
      if (href) {
        const link = child(parent, 'a')
        link.href = href
        link.target = '_blank'
        link.rel = 'noopener noreferrer'
        link.textContent = label
      } else parent.append(label)
    } else if (strong || bold) child(parent, 'strong').textContent = strong || bold
    else child(parent, 'em').textContent = em || italic
    offset = match.index + source.length
  }
  if (offset < text.length) parent.append(text.slice(offset))
}

function cells(line) {
  return line.trim().replace(/^\||\|$/g, '').split('|').map(cell => cell.trim())
}

function tableAt(lines, i) {
  if (!lines[i].includes('|') || !lines[i+1]?.includes('|')) return false
  const divider = cells(lines[i+1])
  return divider.length === cells(lines[i]).length && divider.every(c => /^:?-{3,}:?$/.test(c))
}

export function renderBoard(container, markdown) {
  if (typeof markdown !== 'string' || markdown.length > 16384 || !markdown.trim()) return false
  const lines = markdown.replace(/\r\n?/g, '\n')
    .replace(/[\u0000-\u0008\u000b-\u001f\u007f-\u009f\u200b-\u200f\u202a-\u202e\u2066-\u2069\ufeff]/g, '\uFFFD')
    .split('\n')
  container.replaceChildren()
  let paragraph, list, listType
  for (let i = 0; i < lines.length;) {
    const line = lines[i].trim()
    const title = heading.exec(line)
    const bullet = item.exec(line)
    if (!bullet) list = null
    if (!line) {
      i++
    } else if (line.startsWith('```')) {
      const begin = ++i
      while (i < lines.length && lines[i].trim() !== '```') i++
      child(child(container, 'pre'), 'code').textContent = lines.slice(begin, i).join('\n')
      i++
    } else if (title) {
      inline(child(container, 'h'+title[1].length), title[2])
      i++
    } else if (bullet) {
      const type = /^\d/.test(bullet[1]) ? 'ol' : 'ul'
      if (!list || listType !== type) list = child(container, type)
      listType = type
      inline(child(list, 'li'), bullet[2])
      i++
    } else if (tableAt(lines, i)) {
      const table = child(container, 'table')
      const head = child(child(table, 'thead'), 'tr')
      for (const value of cells(line)) inline(child(head, 'th'), value)
      const body = child(table, 'tbody')
      i += 2
      while (i < lines.length && lines[i].includes('|')) {
        const row = child(body, 'tr')
        for (const value of cells(lines[i++])) inline(child(row, 'td'), value)
      }
    } else {
      if (paragraph) child(paragraph, 'br')
      else paragraph = child(container, 'p')
      inline(paragraph, line)
      i++
      continue
    }
    paragraph = null
  }
  return true
}
