import test from 'node:test'
import assert from 'node:assert/strict'
import {renderBoard} from './board.mjs'

class Element {
  constructor(tag) {
    this.tag = tag
    this.children = []
    this.ownerDocument = {createElement: name => new Element(name)}
  }
  append(...children) { this.children.push(...children) }
  replaceChildren(...children) { this.children = children }
  set textContent(value) { this.replaceChildren(value) }
  get textContent() {
    return this.children.map(child => typeof child === 'string' ? child : child.textContent).join('')
  }
  elements(tag) {
    return this.children.flatMap(child => typeof child === 'string' ? [] :
      [...(child.tag === tag ? [child] : []), ...child.elements(tag)])
  }
}

test('board renders blocks and inline formatting without interpreting code', () => {
  const board = new Element('div')
  const text = [
    '## 说明', '- **第一项**', '- *第二项*', '1. `curl`', '2. 结束', '',
    '| 项目 | 数量 |', '| :--- | ---: |', '| A | 20 |', '| B | 30 |', '',
    '```html', '<img onerror="run()"> **abc**', '```', '一行', '下一行'
  ].join('\n')
  assert.equal(renderBoard(board, text), true)
  assert.equal(board.elements('h2')[0].textContent, '说明')
  assert.equal(board.elements('strong')[0].textContent, '第一项')
  assert.equal(board.elements('em')[0].textContent, '第二项')
  assert.equal(board.elements('ul')[0].elements('li').length, 2)
  assert.equal(board.elements('ol')[0].elements('li').length, 2)
  assert.equal(board.elements('code')[0].textContent, 'curl')
  assert.deepEqual(board.elements('th').map(c => c.textContent), ['项目','数量'])
  assert.deepEqual(board.elements('td').map(c => c.textContent), ['A','20','B','30'])
  assert.equal(board.elements('pre')[0].textContent, '<img onerror="run()"> **abc**')
  assert.equal(board.elements('br').length, 1)
})

test('only explicit web links navigate, with no opener or referrer', () => {
  const board = new Element('div')
  renderBoard(board, '[文档](https://example.org/docs) [说明](http://example.org)')
  const links = board.elements('a')
  assert.deepEqual(links.map(a => a.href), ['https://example.org/docs', 'http://example.org/'])
  for (const link of links) {
    assert.equal(link.target, '_blank')
    assert.match(link.rel, /noopener/)
    assert.match(link.rel, /noreferrer/)
  }
})

test('HTML, images, control characters and unsafe links stay inert', () => {
  const board = new Element('div')
  const invalid = ['javascript:alert(1)', 'JaVaScRiPt:x', 'data:text/html,x', '//example.org',
    'file:///etc/passwd', 'blob:https://example.org/test', 'https://user@example.org',
    'https://exa\tmple.org', 'h\u0000ttps://example.org','https://example.org/%0aevil',
    'https://example.org/\u202edoc', 'https:///example.org']
  renderBoard(board, [
    '<script>alert(1)</script><iframe src="https://example.org"></iframe>',
    '<img src=x onerror=evil> ![远程图片](https://example.org/test.png)',
    ...invalid.map(url => '[跳转]('+url+')')
  ].join('\n'))
  for (const tag of ['img', 'script', 'a', 'iframe']) assert.equal(board.elements(tag).length, 0)
  assert.doesNotMatch(board.textContent, /[\u0000\u202e]/)
})

test('updates replace the board and reject invalid payloads without clearing it', () => {
  const board = new Element('div')
  renderBoard(board, '### 旧内容')
  renderBoard(board, '新内容')
  for (const invalid of [null, {}, '  ', 'x'.repeat(16385)]) {
    assert.equal(renderBoard(board, invalid), false)
    assert.equal(board.textContent, '新内容')
  }
  assert.equal(board.elements('h3').length, 0)
})
