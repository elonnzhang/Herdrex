const preview = document.querySelector('.preview')
const tabs = preview.querySelector('.tabs')
const sessions = preview.querySelector('.mobile')
const workspaces = preview.querySelectorAll('[data-workspace]')
const app = preview.querySelector('.herdr-app')
const tui = preview.querySelector('.tui-app')
const rexProject = preview.querySelector('.rex-project')
const selectedPanes = new Map()
const lastPane = { herdr: 'claude', hc: 'pricing', tmux: 'claude' }

const review = preview.querySelector('.pricing-review')
const shell = preview.querySelector('.shell')
function shellCopy() {
  const copy = shell.cloneNode(true)
  copy.querySelector('.terminal').replaceChildren()
  return copy
}
app.querySelector('.app-panes').append(review.cloneNode(true), shellCopy())
tui.querySelector('.tui-panes').append(shellCopy())

function source(role) {
  if (role === 'review') return review.querySelector('.terminal')
  return document.getElementById(role === 'shell' ? `shell-${preview.dataset.active}` : preview.dataset.active)
}

function render() {
  for (const pane of preview.querySelectorAll('[data-role]')) {
    const from = source(pane.dataset.role)
    const terminal = pane.querySelector('.terminal')
    if (from && from !== terminal && !terminal.contains(from)) {
      terminal.replaceChildren(...Array.from(from.childNodes, node => node.cloneNode(true)))
    }
    terminal.scrollTop = from && 'typed' in from.dataset ? terminal.scrollHeight : 0
  }
}

function renderTabs(container, section) {
  const buttons = section.querySelectorAll('button')
  container.replaceChildren(...Array.from(buttons, button => button.cloneNode(true)))
}

function selectPane(paneId) {
  const active = sessions.querySelector(`[data-pane="${paneId}"]`)
  const section = active.closest('section')
  const project = section.querySelector('h2').textContent
  const backend = document.body.dataset.backend
  const directory = section.dataset.directory || `~/code/${project}`
  const title = active.dataset.title || active.querySelector('span').textContent

  lastPane[backend] = paneId
  selectedPanes.set(project, paneId)
  preview.dataset.active = paneId
  if (preview.dataset.project !== project) {
    renderTabs(tabs, section)
    if (backend === 'hc') {
      renderTabs(app.querySelector('.app-tabs'), section)
      renderTabs(app.querySelector('.agent-list'), section)
      rexProject.value = project
    } else {
      renderTabs(tui.querySelector('.tui-tabs'), section)
      tui.querySelector('.tui-tabs').dataset.session = project
    }
    preview.dataset.project = project
  }

  workspaces.forEach(button => button.setAttribute('aria-pressed', button.dataset.workspace === project))
  preview.querySelectorAll('[data-pane]').forEach(button => {
    button.setAttribute('aria-pressed', button.dataset.pane === paneId)
  })
  preview.querySelectorAll('.project').forEach(label => label.textContent = project)
  preview.querySelectorAll('.directory').forEach(label => label.textContent = directory)
  preview.querySelectorAll('.pane-name').forEach(label => label.textContent = title)
  preview.dataset.directory = directory
  if (backend === 'hc') app.querySelector('.pane-name').prepend(active.querySelector('.tile').cloneNode(true))
  for (const role of ['main', 'shell']) {
    const output = source(role)
    for (const pane of output.parentElement.children) pane.hidden = pane !== output
  }
  preview.querySelectorAll('.input-line input').forEach(input => input.value = '')
  render()
}

const backendNames = {
  herdr: ['the Herdr TUI', 'Herdr TUI'],
  hc: ['Herdr App', 'Herdr App'],
  tmux: ['tmux', 'tmux']
}
const agentFiles = {
  claude: 'src/components/ThemeToggle.tsx',
  codex: 'internal/server/health.go',
  pricing: 'src/pages/index.astro',
  tags: 'src/layouts/Base.astro',
  blog: 'src/content/blog/2026-12-15-mobile.md',
  navigation: 'src/docs/navigation.ts',
  comments: 'docs/events.md',
  readme: 'README.md',
  review: 'src/styles/site.css'
}
const projects = {
  storefront: ['main', 'README.md  package.json  src  tests  vite.config.ts'],
  api: ['feat/health', 'README.md  cmd  go.mod  go.sum  internal'],
  infra: ['staging', 'compose.yaml  deploy.sh  terraform'],
  website: ['main', 'astro.config.mjs  package.json  public  src'],
  core: ['master', 'Cargo.toml  docs  src  tests'],
  plugins: ['main', 'README.md  package.json  plugins'],
  '@macbook/extensions': ['main', 'package.json  src  tests'],
  '@vps/service-api': ['', 'bin  config  logs']
}

function print(target, tag, className, text) {
  const line = document.createElement(tag)
  if (className) line.className = className
  line.textContent = text
  target.append(line)
  return line
}

function ask(target, agent, file, text) {
  if (!text) return
  const chinese = document.documentElement.lang === 'zh-CN'
  const [english, local] = backendNames[document.body.dataset.backend]
  const name = agent === 'codex' ? 'Codex' : 'Claude Code'
  print(target, 'p', 'prompt', text)
  const status = print(target, 'p', 'output', agent === 'codex' ? 'Working…' : '✻ Thinking…')
  setTimeout(() => {
    status.className = 'step'
    status.replaceChildren(
      Object.assign(document.createElement('b'), {textContent: agent === 'codex' ? 'Explored' : 'Read'}),
      ` ${file}`, document.createElement('br'),
      Object.assign(document.createElement('span'), {className: 'output', textContent: `└ Read ${40 + text.length * 7 % 180} lines`})
    )
    print(target, 'p', '', chinese
      ? `这是演示。用 Herdrex 时，这句话会送进 ${local} 里同一个 ${name} pane。`
      : `This is a demo. With Herdrex, your prompt goes to the same ${name} pane in ${english}.`)
    render()
  }, 900)
}

function query(target, text) {
  print(target, 'p', '', `orders=# ${text}`)
  if (!text) return
  if (/^select\b/i.test(text)) {
    print(target, 'pre', '', ' id  | total\n-----+--------\n 42  |  38.00\n 41  |  42.50\n(2 rows)')
  } else if (text === '\\dt') {
    print(target, 'pre', '', ' Schema |   Name    | Type\n--------+-----------+-------\n public | customers | table\n public | orders    | table')
  } else {
    print(target, 'p', '', `ERROR:  syntax error at or near "${text.split(/\s+/)[0]}"`)
  }
}

function command(target, paneId, text) {
  print(target, 'p', '', `❯ ${text}`)
  const [name, ...args] = text.split(/\s+/)
  const [branch, files] = projects[preview.dataset.project]
  const git = {
    __proto__: null,
    status: `On branch ${branch}\nnothing to commit, working tree clean`,
    log: '2fa7e2c Update theme\n6ac128f Add tests\n7315fb1 Fix header'
  }
  const commands = {
    __proto__: null,
    help: () => 'Try ls, pwd, git status, git log, date, echo, whoami or clear.',
    ls: () => files,
    pwd: () => preview.dataset.directory.replace(/^~/, '/Users/rex'),
    echo: () => args.join(' '),
    date: () => new Date().toString().replace(/ GMT.*/, ''),
    whoami: () => 'rex',
    cd: () => '',
    git: () => branch ? git[args[0]] || 'Try git status or git log.' : 'fatal: not a git repository'
  }
  if (paneId === 'vite' && name === 'h') {
    print(target, 'pre', '', '  r + enter  restart the server\n  o + enter  open in browser\n  q + enter  quit')
  } else if (paneId === 'vite' && name === 'r') {
    print(target, 'p', 'green', '[vite] server restarted.')
  } else if (name === 'clear') {
    target.replaceChildren()
  } else if (name) {
    const output = commands[name]?.() ?? `zsh: command not found: ${name}`
    if (output) print(target, 'pre', '', output)
  }
}

function run(role, text) {
  const target = source(role)
  const paneId = preview.dataset.active
  const tile = sessions.querySelector(`[data-pane="${paneId}"] .tile`)
  target.dataset.typed = ''
  if (role === 'review') {
    ask(target, 'codex', agentFiles.review, text)
  } else if (role === 'main' && tile.matches('.claude, .codex')) {
    ask(target, tile.matches('.codex') ? 'codex' : 'claude', agentFiles[paneId], text)
  } else if (role === 'main' && paneId === 'database') {
    query(target, text)
  } else {
    command(target, paneId, text)
  }
  render()
}

function inputsFor(input) {
  return preview.querySelectorAll(`[data-role="${input.closest('[data-role]').dataset.role}"] .input-line input`)
}

preview.addEventListener('input', event => {
  if (!event.target.matches('.input-line input')) return
  inputsFor(event.target).forEach(input => input.value = event.target.value)
})

preview.addEventListener('keydown', event => {
  if (!event.target.matches('.input-line input') || event.key !== 'Enter' || event.isComposing) return
  const text = event.target.value.trim()
  inputsFor(event.target).forEach(input => input.value = '')
  run(event.target.closest('[data-role]').dataset.role, text)
})

for (const section of sessions.querySelectorAll('section')) {
  const project = section.querySelector('h2').textContent
  selectedPanes.set(project, section.querySelector('button').dataset.pane)
  if (section.closest('.sessions').dataset.for === 'hc') rexProject.add(new Option(project, project))
}

rexProject.addEventListener('change', () => selectPane(selectedPanes.get(rexProject.value)))
selectPane('claude')

function showView(view) {
  preview.dataset.view = view
  preview.querySelectorAll('.dock button').forEach(button => {
    button.setAttribute('aria-pressed', button.dataset.view === view)
  })
}

function selectCommand(button) {
  const group = button.closest('.commands')
  const choices = Array.from(group.querySelectorAll('.options button'))
  const index = choices.indexOf(button)
  choices.forEach(item => item.setAttribute('aria-pressed', item === button))
  group.querySelectorAll('code').forEach((code, i) => code.hidden = i !== index)
  group.querySelectorAll('p').forEach((note, i) => note.hidden = i !== index)
  group.querySelector('.copy-action span').textContent = ''
  group.querySelector('.copy-action use').setAttribute('href', '#copy')
}

function chooseConnection(connection) {
  const backend = connection === 'ssh' ? 'herdr' : connection
  document.body.dataset.backend = backend
  selectCommand(document.querySelector(`[data-connect="${connection}"]`))
  document.querySelectorAll('[data-source]').forEach(button => {
    button.setAttribute('aria-pressed', button.dataset.source === backend)
  })
  preview.querySelectorAll('.host').forEach(label => label.textContent = backend)
  showView(backend)
  selectPane(lastPane[backend])
}

const detail = document.querySelector('#app-detail')
const expand = app.querySelector('.expand')
expand.addEventListener('click', () => {
  detail.querySelector('.app-zoom').append(app)
  detail.showModal()
})
detail.addEventListener('close', () => {
  preview.querySelector('.app-panel').append(app)
  expand.focus({preventScroll: true})
})
detail.querySelector('button').addEventListener('click', () => detail.close())
detail.addEventListener('click', event => {
  if (event.target === detail) detail.close()
})

preview.addEventListener('click', event => {
  const typing = event.target.closest('[data-role]')
  if (typing && !event.target.closest('button, input') && !getSelection().toString() && !window.matchMedia('(pointer: coarse)').matches) {
    typing.querySelector('.input-line input').focus({preventScroll: true})
  }
  const button = event.target.closest('button')
  if (!button) return
  const pane = button.dataset.pane || selectedPanes.get(button.dataset.workspace)
  if (pane) {
    selectPane(pane)
  } else if (button.dataset.view === 'rex') {
    showView('rex')
  } else if (button.dataset.view) {
    chooseConnection(button.dataset.view)
  }
})

for (const button of document.querySelectorAll('[data-source], .options button')) {
  button.addEventListener('click', () => {
    const connection = button.dataset.source || button.dataset.connect
    if (connection) chooseConnection(connection)
    else selectCommand(button)
  })
}

const copyAction = document.querySelector('#copy-action')
for (const snippet of document.querySelectorAll('.snippet')) {
  const button = copyAction.content.firstElementChild.cloneNode(true)
  const status = button.querySelector('span')
  const icon = button.querySelector('use')
  snippet.append(button)
  let reset
  button.addEventListener('click', async () => {
    const code = snippet.querySelector('code:not([hidden])')
    const chinese = document.documentElement.lang === 'zh-CN'
    try {
      await navigator.clipboard.writeText(code.textContent)
      if (code.hidden) return
      icon.setAttribute('href', '#check')
      status.textContent = chinese ? '已复制' : 'Copied'
    } catch {
      if (code.hidden) return
      const selection = window.getSelection()
      selection.selectAllChildren(code)
      status.textContent = chinese ? '已选中，请手动复制' : 'Selected for manual copy'
    }
    clearTimeout(reset)
    reset = setTimeout(() => {
      status.textContent = ''
      icon.setAttribute('href', '#copy')
    }, 2200)
  })
}

const language = document.querySelector('#language')
const translations = Array.from(document.querySelectorAll('[data-zh], [data-label]'), element => ({
  element,
  english: element.dataset.label ? element.getAttribute('aria-label') : element.textContent
}))

function setLanguage(chinese) {
  document.documentElement.lang = chinese ? 'zh-CN' : 'en'
  document.title = chinese ? 'Herdrex — 在 Rex 里使用 Herdr TUI、hc 和 tmux' : 'Herdrex — Herdr TUI, hc (herdr-core) and tmux in Rex'
  for (const {element, english} of translations) {
    if (element.dataset.label) {
      element.setAttribute('aria-label', chinese ? element.dataset.label : english)
    } else {
      element.textContent = chinese ? element.dataset.zh : english
    }
  }
  document.querySelectorAll('.docs').forEach(link => {
    link.href = chinese
      ? 'https://github.com/elonnzhang/Herdrex/blob/main/docs/USAGE.md'
      : 'https://github.com/elonnzhang/Herdrex#usage'
  })
  language.setAttribute('aria-label', chinese ? 'Switch to English' : '切换到中文')
  const label = language.querySelector('span')
  label.lang = chinese ? 'en' : 'zh-CN'
  label.textContent = chinese ? 'English' : '中文'
}

language.addEventListener('click', () => setLanguage(document.documentElement.lang === 'en'))
setLanguage(navigator.language.startsWith('zh'))

function syncHash(instant) {
  if (location.hash === '#how-to-work') {
    history.replaceState(null, '', '#how-it-works')
  } else if (!instant) {
    return
  }
  if (location.hash.length > 1) {
    document.getElementById(decodeURIComponent(location.hash.slice(1)))?.scrollIntoView({
      behavior: instant ? 'instant' : 'auto'
    })
  }
}

window.addEventListener('hashchange', () => syncHash(false))
syncHash(true)
requestAnimationFrame(() => { document.documentElement.dataset.ready = '' })
