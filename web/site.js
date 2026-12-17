const preview = document.querySelector('.preview')
const tabs = preview.querySelector('.tabs')
const sessions = preview.querySelector('.mobile')
const workspaces = preview.querySelectorAll('[data-workspace]')
const app = preview.querySelector('.herdr-app')
const rexProject = preview.querySelector('.rex-project')
const selectedPanes = new Map()
const lastPane = { herdr: 'claude', hc: 'pricing' }

app.querySelector('.app-panes').append(preview.querySelector('.pricing-review').cloneNode(true))

function renderTabs(container, section) {
  const buttons = section.querySelectorAll('button')
  container.replaceChildren(...Array.from(buttons, button => button.cloneNode(true)))
}

function selectPane(paneId) {
  const active = sessions.querySelector(`[data-pane="${paneId}"]`)
  const section = active.closest('section')
  const project = section.querySelector('h2').textContent
  const backend = active.closest('.sessions').dataset.for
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
  const output = document.getElementById(paneId)
  for (const pane of output.parentElement.children) pane.hidden = pane !== output
  if (backend === 'hc') {
    app.querySelector('.pane-name').prepend(active.querySelector('.tile').cloneNode(true))
    app.querySelector('.terminal').replaceChildren(...Array.from(output.children, node => node.cloneNode(true)))
  }
}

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
  document.title = chinese ? 'Herdrex — 在 Rex 里使用 Herdr TUI 和 hc' : 'Herdrex — Herdr TUI and hc (herdr-core) in Rex'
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
