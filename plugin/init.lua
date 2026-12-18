-- herdrex for Rex: serve a Herdr as a Rex host, list and stop the bridges
-- running on this Mac, and open Herdr's own TUI in a floating pane.
--
-- `herdrex rex install` writes this file (plugin/init.lua in the herdrex repo) and loads it from Rex's config:
--
--   dofile("/path/to/plugins/herdrex/init.lua").setup({ bin = "/path/to/herdrex" })
--
-- Rex runs these actions on this machine, from the bundled server's config,
-- even when the focused session is on a remote host. So every herdrex command
-- here runs on this Mac, and `herdrex ls` here lists this Mac's bridges. The
-- floating Herdr TUI is a pane of the focused session, so it opens only in a
-- session on this Mac: in a session of a herdrex host the pane would be a
-- Herdr pane itself, and Herdr refuses to nest.

local M = {}

local SHELL = "com.superlogical.terminal.shell"
local CATEGORY = "herdrex"
-- How long a bridge started over SSH may take to show up in herdrex ls,
-- staying under Rex's 30s action timeout so h:kill() can run on timeout.
local SSH_WAIT = 20

-- A non-interactive server has a short PATH. herdrex looks up herdr, ssh and
-- rex on it, so the usual install directories go first.
local function default_path()
  local home = os.getenv("HOME") or ""
  return table.concat({
    home .. "/.local/bin",
    home .. "/go/bin",
    home .. "/.cargo/bin",
    "/opt/homebrew/bin",
    "/usr/local/bin",
    "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS",
    os.getenv("PATH") or "/usr/bin:/bin:/usr/sbin:/sbin",
  }, ":")
end

-- fail ends an action with a message Rex shows to the person.
local function fail(msg)
  error(msg, 0)
end

-- trim strips leading and trailing whitespace.
local function trim(s)
  return (tostring(s or ""):gsub("^%s+", ""):gsub("%s+$", ""))
end

-- tail is the last n lines of s.
-- short shows a path with the home directory as ~.
local function short(path)
  local home = os.getenv("HOME")
  if type(path) ~= "string" or home == nil or home == "" then return path end
  if path:sub(1, #home) == home then return "~" .. path:sub(#home + 1) end
  return path
end

-- TUI_LABEL names the floating pane the TUI action opens, so a second run
-- finds it and brings it back instead of opening another on top of it.
local TUI_LABEL = "Herdr TUI"

local function join(a, b)
  if a == "" then return b end
  if a == "/" then return "/" .. b end
  return a:gsub("/+$", "") .. "/" .. b
end

-- default_socket matches pkg/herdr.SocketPath("") for this host's default Herdr.
local function default_socket()
  local p = os.getenv("HERDR_SOCKET_PATH")
  if p ~= nil then return p end
  local cfg = os.getenv("XDG_CONFIG_HOME")
  local dir
  if cfg ~= nil then
    dir = join(cfg, "herdr")
  else
    local home = os.getenv("HOME")
    if home ~= nil then
      dir = join(join(home, ".config"), "herdr")
    else
      dir = join(os.getenv("TMPDIR") or "/tmp", "herdr")
    end
  end
  local s = os.getenv("HERDR_SESSION")
  if s and #s > 0 and #s <= 64 and s ~= "." and s ~= ".." and s ~= "default" and s:match("^[A-Za-z0-9%.%_%-]+$") then
    dir = join(join(dir, "sessions"), s)
  end
  return join(dir, "herdr.sock")
end

-- default_hc_socket matches pkg/hc.SocketPath("") for this host's default hc.
local function default_hc_socket()
  local p = os.getenv("HC_SOCKET")
  if p ~= nil and p ~= "" then return p end
  local state = os.getenv("XDG_STATE_HOME")
  if state == nil or state == "" then
    local home = os.getenv("HOME")
    if home ~= nil and home ~= "" then
      state = join(join(home, ".local"), "state")
    else
      state = os.getenv("TMPDIR") or "/tmp"
    end
  end
  local s = os.getenv("HC_SESSION")
  if not s or #s == 0 then s = "default" end
  local primary = join(join(join(state, "herdr-core"), s), s .. ".sock")
  local rt = os.getenv("XDG_RUNTIME_DIR")
  if rt ~= nil and rt ~= "" then
    local f, _, code = io.open(primary, "r")
    if f then f:close() end
    -- Existing Unix sockets return non-ENOENT (e.g. EOPNOTSUPP/ENXIO) on io.open;
    -- fall back to XDG_RUNTIME_DIR only when primary is missing (ENOENT = 2).
    if f == nil and code == 2 then
      local alt = join(join(join(rt, "herdr-core"), s), s .. ".sock")
      local af, _, acode = io.open(alt, "r")
      if af then af:close() end
      if af ~= nil or acode ~= 2 then
        return alt
      end
    end
  end
  return primary
end

local function hc_target(b, socket)
  if b and b.ssh_host and b.ssh_host ~= "" then
    return b.ssh_host, "hc: " .. b.ssh_host .. " over SSH"
  end
  if type(socket) == "string" then
    local tmp_id = socket:match("^/tmp/herdrex%-hc%-([%w]+)/hc%.sock$")
    if tmp_id then return "new " .. tmp_id:sub(1, 6), "a new herdr-core (hc)" end
    if socket:sub(1, 8) == "connect:" then
      local sess = socket:sub(9)
      return sess, "herdr-core (" .. sess .. ")"
    end
    local dir, base = socket:match("/herdr%-core/([^/]+)/([^/]+)%.sock$")
    if dir and dir == base then return dir, "herdr-core (" .. dir .. ")" end
  end
  if b and b.temporary then
    return short(socket or default_hc_socket()), "a new herdr-core (hc)"
  end
  local s = short(socket or default_hc_socket())
  return s, "hc: " .. s
end

local function tmux_target(b, socket)
  local sock = (type(socket) == "string" and socket ~= "") and socket or "default"
  if b and b.ssh_host and b.ssh_host ~= "" then
    return b.ssh_host, "tmux: " .. b.ssh_host .. " over SSH"
  end
  if b and b.temporary then
    return short(sock), "a new tmux"
  end
  local s = short(sock)
  return s, "tmux: " .. s
end

local function has_local_tui(b)
  return not (b and (b.backend == "hc" or b.backend == "tmux") and b.ssh_host and b.ssh_host ~= "")
end

local function herdr_target(b, socket)
  local sock = socket or default_socket()
  if b and b.ssh_host and b.ssh_host ~= "" then
    local lbl = b.ssh_host
    local ssh_id = type(socket) == "string" and socket:match("/herdrex%-([%w]+)/herdr%.sock$")
    if ssh_id then
      lbl = b.ssh_host .. " · " .. ssh_id:sub(1, 6)
    elseif socket and socket ~= default_socket() then
      lbl = b.ssh_host .. " " .. short(socket)
    end
    return lbl, b.ssh_host .. " over SSH"
  end
  if type(sock) == "string" then
    local tmp_id = sock:match("^/tmp/herdrex%-([%w]+)/herdr%.sock$")
    if tmp_id then return "new " .. tmp_id:sub(1, 6), "a new Herdr" end
    local sess = sock:match("/herdr/sessions/([^/]+)/herdr%.sock$")
    if sess then return sess, "Herdr (" .. sess .. ")" end
  end
  if b and b.temporary then
    return short(sock), "a new Herdr"
  end
  if socket == nil or sock == default_socket() then
    return "default", "Herdr (default)"
  end
  local s = short(sock)
  return s, s
end

local function tui_label(b, socket)
  if b and b.backend == "hc" then
    local lbl = hc_target(b, socket or default_hc_socket())
    return "hc TUI (" .. lbl .. ")"
  end
  if b and b.backend == "tmux" then
    local lbl = tmux_target(b, socket)
    return "tmux (" .. lbl .. ")"
  end
  local lbl = herdr_target(b, socket)
  return TUI_LABEL .. " (" .. lbl .. ")"
end

local function tail(s, n)
  local lines = {}
  for line in tostring(s or ""):gmatch("[^\n]+") do lines[#lines + 1] = line end
  local from = math.max(1, #lines - n + 1)
  return table.concat(lines, "\n", from)
end

function M.setup(opts)
  opts = opts or {}
  local bin = opts.bin or "herdrex"
  local herdr = opts.herdr or "herdr"
  local hc_bin = opts.hc or "hc"
  local tmux_bin = opts.tmux or "tmux"
  local prefix = opts.prefix
  if prefix == nil then
    prefix = "hix"
  elseif prefix == false then
    prefix = ""
  elseif type(prefix) ~= "string" then
    fail("herdrex: opts.prefix must be a string or false")
  end
  local function action_title(text)
    if prefix == "" then return text end
    return prefix .. ": " .. text
  end
  local KW = "hix hx hrx herdrex "
  local env = { PATH = opts.path or default_path() }

  -- herdrex runs bin with args and returns its result, or fails the action
  -- with what it printed.
  local function herdrex(args, timeout)
    local argv = { bin }
    for _, a in ipairs(args) do argv[#argv + 1] = a end
    local r, err = rex.exec(argv, { env = env, timeout = timeout or 20 })
    if r == nil then
      fail("herdrex: cannot run " .. bin .. ": " .. tostring(err) .. ". Run `herdrex rex install` again.")
    end
    return r
  end

  local function resolve_bin(cmd_name)
    if cmd_name:find("/", 1, true) then return cmd_name end
    local r = rex.exec({ "sh", "-c", 'command -v "$1"', "sh", cmd_name }, { env = env, timeout = 5 })
    if r and r.ok then
      local p = trim(r.stdout)
      if p ~= "" and p:find("/", 1, true) then return p end
    end
    fail("herdrex: cannot find " .. cmd_name .. " on PATH")
  end

  -- bridges are the bridges running on this Mac, oldest first.
  local function bridges()
    local r = herdrex({ "ls", "--json" }, 10)
    if not r.ok then fail("herdrex ls: " .. trim(r.stderr)) end
    local list, err = rex.json.decode(r.stdout)
    if type(list) ~= "table" then fail("herdrex ls: " .. tostring(err)) end
    return list
  end

  local function url_of(b) return (b.urls and b.urls[1]) or "?" end

  local function what(b)
    if b.backend == "hc" then
      local _, desc = hc_target(b, b.herdr_socket)
      return desc
    end
    if b.backend == "tmux" then
      local _, desc = tmux_target(b, b.herdr_socket)
      return desc
    end
    local _, desc = herdr_target(b, b.herdr_socket)
    return desc
  end

  local function item(b)
    local ver = (type(b.version) == "string" and b.version ~= "") and (" · " .. b.version) or ""
    local mode = b.daemon == true and " · daemon" or (b.daemon == false and " · foreground" or "")
    return {
      id = tostring(b.pid),
      title = url_of(b),
      subtitle = what(b),
      detail = "pid " .. b.pid .. ver .. mode,
      icon = "server",
    }
  end

  -- pick_bridge asks which running bridge, or takes the only one.
  local function pick_bridge(list, title)
    if #list == 1 then return list[1] end
    local items = {}
    for _, b in ipairs(list) do items[#items + 1] = item(b) end
    local id, why = rex.ui.pick({ title = title, items = items })
    if id == nil then
      if why == "cancelled" then return nil end
      fail("herdrex: no answer (" .. tostring(why) .. ")")
    end
    for _, b in ipairs(list) do
      if tostring(b.pid) == id then return b end
    end
  end

  -- served tells the person where a new bridge is, and offers Rex.app's
  -- Add Remote Host dialog, since Rex.app keeps its own host list.
  local function served(ctx, b, ask)
    if ask or ctx.origin == "key" or ctx.origin == "palette" then
      local choice = rex.ui.pick({
        title = "Serving " .. url_of(b),
        items = {
          { id = "add", title = "Add as remote host…", subtitle = what(b) .. " · " .. url_of(b), icon = "plus" },
          { id = "done", title = "Done", icon = "star" },
        },
      })
      if choice == "add" then pcall(rex.client.queue, "client.host.add") end
    end
    return { pid = b.pid, url = url_of(b) }
  end

  -- start_daemon runs herdrex [subcmd] --daemon with args. herdrex picks the
  -- port: the backend's own, or the first free one of its fallbacks.
  local function start_daemon(subcmd, args)
    local argv = {}
    if subcmd ~= nil then argv[#argv + 1] = subcmd end
    argv[#argv + 1] = "--daemon"
    for _, a in ipairs(args) do argv[#argv + 1] = a end
    local r = herdrex(argv, 15)
    local out = trim(r.stderr .. "\n" .. r.stdout)
    if not r.ok then fail("herdrex did not start:\n" .. tail(out, 6)) end
    local pid = tonumber(out:match("in the background as pid (%d+)"))
    for _, b in ipairs(bridges()) do
      if b.pid == pid then return b end
    end
    fail("herdrex started as pid " .. tostring(pid) .. " but herdrex ls does not list it")
  end

  -- start_ssh runs herdrex --remote ssh://HOST in the background, logging to
  -- a file, and waits until it serves. It picks its own port. HOST may be
  -- written with or without ssh:// (in any case). A running one is found by
  -- its log, which herdrex ls reports, or by ssh_host, which herdrex ls lists
  -- as written but URL-escaped, without ssh:// and a bare trailing /.
  local function start_ssh(host)
    local url = host:match("^[Ss][Ss][Hh]://") and ("ssh://" .. host:sub(7)) or ("ssh://" .. host)
    local name = (url:sub(7):gsub("^([^/]*)/$", "%1"))
    local dest = name:match("^[^/]*")
    if dest == "" or not dest:match("^[%w%._@:%[%]%-]+$") or dest:match("^%-") or dest:match("@%-") then
      fail("herdrex: " .. host .. " is not an SSH destination")
    end
    local log = (os.getenv("HOME") or "/tmp") .. "/Library/Logs/herdrex/ssh-" .. name:gsub("[^%w%.%-]", "_") .. ".log"
    local function mine(b)
      return (b.log == log or b.ssh_host == name) and b.backend ~= "hc" and b.backend ~= "tmux"
    end
    for _, b in ipairs(bridges()) do
      if mine(b) then return b end
    end
    -- HERDREX_DAEMON_LOG puts the log in the bridge's registry record.
    local start_env = {}
    for k, v in pairs(env) do start_env[k] = v end
    start_env.HERDREX_DAEMON_LOG = log
    local h, err = rex.exec.start({ "sh", "-c",
      'mkdir -p "$(dirname "$2")" && exec "$0" --remote "$1" >>"$2" 2>&1 </dev/null', bin, url, log },
      { env = start_env, detach = true, stdout = false, stderr = false })
    if h == nil then fail("herdrex --remote: " .. tostring(err)) end
    local deadline = os.time() + SSH_WAIT
    while os.time() < deadline do
      for _, b in ipairs(bridges()) do
        if mine(b) then return b end
      end
      local r = h:wait(0.5)
      if r ~= nil then
        local f = io.open(log, "r")
        local text = f and f:read("*a") or ""
        if f then f:close() end
        fail("herdrex --remote " .. url .. " stopped:\n" .. tail(text, 6))
      end
    end
    for _, b in ipairs(bridges()) do
      if mine(b) then return b end
    end
    h:kill()
    fail("herdrex --remote " .. url .. " did not serve within " .. SSH_WAIT .. "s; its log is " .. log)
  end

  local function start(ctx, args)
    local ask = (args == nil or args.source == nil)
    local source = args and args.source
    if source == nil then
      local why
      source, why = rex.ui.pick({
        title = "Serve which Herdr?",
        items = {
          { id = "default", title = "This Host's Herdr", subtitle = "The Herdr that herdr itself finds", icon = "terminal" },
          { id = "new", title = "A new Herdr", subtitle = "Under /tmp, removed when the bridge stops", icon = "plus" },
          { id = "hc", title = "This Host's herdr-core (hc)", subtitle = "herdrex hc (local + remote hc machines)", icon = "terminal" },
          { id = "hc-new", title = "A new herdr-core (hc)", subtitle = "Under /tmp, removed when the bridge stops", icon = "plus" },
          { id = "ssh", title = "A Herdr over SSH…", subtitle = "herdrex --remote ssh://HOST", icon = "globe" },
        },
      })
      if source == nil then
        if why == "cancelled" then return nil end
        fail("herdrex: no answer (" .. tostring(why) .. ")")
      end
    end
    if source == "default" then
      local sock = default_socket()
      for _, b in ipairs(bridges()) do
        if (not b.backend or b.backend == "" or b.backend == "herdr") and not b.temporary and (not b.ssh_host or b.ssh_host == "") and b.herdr_socket == sock then
          return served(ctx, b, ask)
        end
      end
      return served(ctx, start_daemon(nil, {}), ask)
    end
    if source == "new" then return served(ctx, start_daemon(nil, { "--new" }), ask) end
    if source == "hc" then
      local sock = default_hc_socket()
      for _, b in ipairs(bridges()) do
        if b.backend == "hc" and not b.temporary and (not b.ssh_host or b.ssh_host == "") and b.herdr_socket == sock then
          return served(ctx, b, ask)
        end
      end
      return served(ctx, start_daemon("hc", {}), ask)
    end
    if source == "hc-new" then return served(ctx, start_daemon("hc", { "--new" }), ask) end
    if source ~= "ssh" then fail("herdrex: source must be default, new, hc, hc-new or ssh") end
    local host = args and args.host
    if host == nil then
      local why
      host, why = rex.ui.input({ title = "SSH host", placeholder = "user@host, a ~/.ssh/config Host, or ssh://user@host:port" })
      if host == nil then
        if why == "cancelled" then return nil end
        fail("herdrex: no answer (" .. tostring(why) .. ")")
      end
    end
    host = trim(host)
    if host == "" then return nil end
    return served(ctx, start_ssh(host), ask)
  end

  local function stop(ctx, args)
    args = args or {}
    local list = bridges()
    if #list == 0 then fail("herdrex: no bridge is running") end
    local argv = { "stop", "--wait", "10s" }
    if args.all then
      argv[#argv + 1] = "--all"
    else
      local pid = args.pid
      if pid == nil then
        local items = {}
        for _, b in ipairs(list) do items[#items + 1] = item(b) end
        if #list > 1 then items[#items + 1] = { id = "all", title = "All of them", icon = "gear" } end
        local id, why = rex.ui.pick({ title = "Stop which bridge?", items = items })
        if id == nil then
          if why == "cancelled" then return nil end
          fail("herdrex: no answer (" .. tostring(why) .. ")")
        end
        if id == "all" then argv[#argv + 1] = "--all" else pid = tonumber(id) end
      end
      if pid ~= nil then argv[#argv + 1] = tostring(pid) end
    end
    local r = herdrex(argv, 25)
    if not r.ok then fail("herdrex stop: " .. trim(r.stderr)) end
    return { stopped = trim(r.stdout) }
  end

  local function tui(ctx, args)
    if ctx.server ~= nil then
      fail("herdrex: open the Herdr TUI from a session on this Mac. In this session the pane would run on "
        .. tostring(ctx.server) .. ", and in a herdrex host's session it would be a Herdr pane, where Herdr refuses to nest.")
    end
    if ctx.session_id == nil then
      fail("herdrex: open or focus a session on this Mac first")
    end
    local list = bridges()
    local picked, socket
    if args and args.pid then
      for _, b in ipairs(list) do
        if b.pid == args.pid then
          picked, socket = b, b.herdr_socket
        end
      end
      if picked == nil then fail("herdrex: no bridge runs as pid " .. args.pid) end
      if not has_local_tui(picked) then
        fail("herdrex: bridge pid " .. picked.pid .. " serves " .. picked.backend .. " over SSH (" .. picked.ssh_host .. ") and has no local TUI socket")
      end
    elseif #list > 0 then
      local tui_list = {}
      for _, b in ipairs(list) do
        if has_local_tui(b) then tui_list[#tui_list + 1] = b end
      end
      if #tui_list == 0 then
        fail("herdrex: running bridges are over SSH without a local TUI socket")
      end
      picked = pick_bridge(tui_list, "Open which TUI?")
      if picked == nil then return nil end
      socket = picked.herdr_socket
    end
    local label = tui_label(picked, socket)
    -- A TUI pane this action opened for the same Herdr is still in the session: bring it back.
    local view = rex.session.view({ session_id = ctx.session_id })
    for _, w in ipairs(view and view.windows or {}) do
      for _, l in ipairs(w.layers or {}) do
        local blk = l.blocks and l.blocks[1]
        if l.kind == "floating" and blk and blk.label == label then
          rex.session.focus_window({ session_id = ctx.session_id, window_id = w.window_id })
          local _, err = rex.session.set_layer_state({ session_id = ctx.session_id, layer_id = l.layer_id,
            state = "normal", focus = true })
          if err then fail("herdrex: cannot bring back the Herdr TUI: " .. tostring(err)) end
          return { layer_id = l.layer_id, herdr_socket = socket, reused = true }
        end
      end
    end
    -- Without a bridge, herdr finds this Mac's own Herdr as it always does.
    local options
    if picked and picked.backend == "hc" then
      local hc_env = {
        HERDR_ENV = false,
        HC_TERMINAL_ID = false,
        HC_TERMINAL_SOCKET = false,
      }
      if type(socket) == "string" and socket:sub(1, 8) == "connect:" then
        hc_env.HC_SESSION = socket:sub(9)
        hc_env.HC_SOCKET = false
      else
        hc_env.HC_SOCKET = socket or false
        hc_env.HC_SESSION = false
        if type(socket) == "string" then
          local tmpdir = socket:match("^(/tmp/herdrex%-hc%-[%w]+)/hc%.sock$")
          if tmpdir ~= nil then
            hc_env.XDG_STATE_HOME = join(tmpdir, "state")
            hc_env.XDG_CONFIG_HOME = join(tmpdir, "config")
          end
        end
      end
      options = {
        command = { resolve_bin(hc_bin) },
        env = hc_env,
        exit = { on_completion = true },
      }
    elseif picked and picked.backend == "tmux" then
      local tmux_cmd = { resolve_bin(tmux_bin), "-u" }
      if type(socket) == "string" and socket:find("/", 1, true) then
        tmux_cmd[#tmux_cmd + 1] = "-S"
        tmux_cmd[#tmux_cmd + 1] = socket
      elseif type(socket) == "string" and socket ~= "" then
        tmux_cmd[#tmux_cmd + 1] = "-L"
        tmux_cmd[#tmux_cmd + 1] = socket
      end
      tmux_cmd[#tmux_cmd + 1] = "attach"
      options = {
        command = tmux_cmd,
        env = { TMUX = false, TMUX_PANE = false, HERDR_ENV = false },
        exit = { on_completion = true },
      }
    else
      options = {
        command = { resolve_bin(herdr) },
        env = { HERDR_SOCKET_PATH = socket or false, HERDR_ENV = false },
        exit = { on_completion = true },
      }
    end
    local r, err = rex.session.new_layer({
      session_id = ctx.session_id,
      bounds = { 0.06, 0.06, 0.88, 0.88 },
      layout = { block = { flavor = SHELL, options = options, label = label } },
      focus = true,
    })
    if r == nil then fail("herdrex: cannot open a floating pane: " .. tostring(err)) end
    return { layer_id = r.layer_id, herdr_socket = socket }
  end

  local function pick_hc_bridge(args, title)
    local all_list = bridges()
    local list, remote_list = {}, {}
    for _, b in ipairs(all_list) do
      if b.backend == "hc" then
        if b.ssh_host and b.ssh_host ~= "" then
          remote_list[#remote_list + 1] = b
        else
          list[#list + 1] = b
        end
      end
    end
    if args and args.pid then
      for _, b in ipairs(list) do
        if b.pid == args.pid then return b end
      end
      for _, b in ipairs(remote_list) do
        if b.pid == args.pid then
          fail("herdrex: bridge pid " .. args.pid .. " serves remote herdr-core on " .. b.ssh_host .. " and has no local hc socket")
        end
      end
      for _, b in ipairs(all_list) do
        if b.pid == args.pid then
          fail("herdrex: bridge pid " .. args.pid .. " is not a herdrex hc bridge")
        end
      end
      fail("herdrex: no herdrex hc bridge runs as pid " .. args.pid .. "; start one first with `herdrex hc`")
    end
    if #list == 0 then
      if #remote_list > 0 then
        fail("herdrex: bridge pid " .. remote_list[1].pid .. " serves remote herdr-core on " .. remote_list[1].ssh_host .. " and has no local hc socket; start a local bridge with `herdrex hc`")
      end
      fail("herdrex: no herdrex hc bridge is running; start one first with `herdrex hc`")
    end
    return pick_bridge(list, title)
  end

  local function run_hc_json(pid, subcmd, flags, posargs, timeout)
    local argv = { "rex", "hc", "--pid", tostring(pid), subcmd, "--json" }
    if flags then
      for _, f in ipairs(flags) do argv[#argv + 1] = f end
    end
    if posargs and #posargs > 0 then
      argv[#argv + 1] = "--"
      for _, a in ipairs(posargs) do argv[#argv + 1] = a end
    end
    local r = herdrex(argv, timeout or 20)
    if not r.ok then
      local msg = trim(r.stderr)
      if msg == "" then msg = trim(r.stdout) end
      if msg == "" then
        msg = "command failed" .. (r.code and (" (exit " .. tostring(r.code) .. ")") or "")
      end
      fail("herdrex rex hc: " .. msg)
    end
    local res, err = rex.json.decode(r.stdout)
    if type(res) ~= "table" then fail("herdrex rex hc: " .. tostring(err)) end
    return res
  end

  local function hc_term_cmd(t)
    if type(t.foreground) == "table" and type(t.foreground.name) == "string" and t.foreground.name ~= "" then
      return t.foreground.name
    end
    if type(t.template) == "string" and t.template ~= "" then
      return t.template
    end
    if type(t.argv) == "table" and type(t.argv[1]) == "string" and t.argv[1] ~= "" then
      return (t.argv[1]:gsub("^.*/", ""))
    end
    if type(t.title) == "string" and t.title ~= "" then
      return t.title
    end
    return ""
  end

  local function hc_term_detail(t)
    if t.state == "finished" then
      if type(t.exit_code) == "number" then
        return "exited " .. tostring(t.exit_code)
      end
      if type(t.signal) == "string" and t.signal ~= "" then
        return "sig " .. t.signal
      end
      if type(t.reason) == "string" and t.reason ~= "" then
        return t.reason
      end
      return "finished"
    end
    if type(t.status) == "string" and t.status ~= "" then
      return t.status
    end
    return "live"
  end

  local function hc_term_item(t)
    local addr = tostring(t.address or t.id or "?")
    local title = addr
    if type(t.name) == "string" and t.name ~= "" then
      title = title .. " · " .. t.name
    end
    local cmd = hc_term_cmd(t)
    if cmd ~= "" and cmd ~= t.name then
      title = title .. " (" .. cmd .. ")"
    end
    local sub = ""
    if type(t.cwd) == "string" and t.cwd ~= "" then
      sub = short(t.cwd)
    end
    return {
      id = addr,
      title = title,
      subtitle = sub,
      detail = hc_term_detail(t),
      icon = (t.state == "finished") and "gear" or "terminal",
    }
  end

  local function hc_prune(ctx, args, mode)
    local b = pick_hc_bridge(args, "Prune finished terminals on which hc bridge?")
    if b == nil then return nil end
    local should_prompt = (mode == "prompt")
      or (mode ~= "confirmed" and ctx ~= nil and (ctx.origin == "key" or ctx.origin == "palette"))
    if should_prompt then
      local ls_res = run_hc_json(b.pid, "ls", { "--all" }, nil, 20)
      local finished = 0
      for _, t in ipairs(ls_res.terminals or {}) do
        if t.state == "finished" then finished = finished + 1 end
      end
      if finished == 0 then fail("herdrex: no finished hc terminals to prune") end
      local choice, why = rex.ui.pick({
        title = "Prune " .. tostring(finished) .. " finished terminal" .. (finished == 1 and "" or "s") .. "?",
        items = {
          {
            id = "prune",
            title = "Remove all finished terminals (hc prune)",
            subtitle = tostring(finished) .. " finished · " .. what(b),
            icon = "gear",
          },
          { id = "cancel", title = "Cancel", icon = "star" },
        },
      })
      if choice == nil then
        if why == "cancelled" then return nil end
        fail("herdrex: no answer (" .. tostring(why) .. ")")
      end
      if choice ~= "prune" then return nil end
    end
    local res = run_hc_json(b.pid, "prune", nil, nil, 25)
    return { pid = b.pid, removed = res.removed or {}, count = res.count or 0 }
  end

  local function hc_rm(ctx, args)
    args = args or {}
    local b = pick_hc_bridge(args, "Remove finished terminal on which hc bridge?")
    if b == nil then return nil end
    local target = (type(args.terminal) == "string") and trim(args.terminal) or ""
    if target == "" then
      local ls_res = run_hc_json(b.pid, "ls", { "--all" }, nil, 20)
      local finished = {}
      for _, t in ipairs(ls_res.terminals or {}) do
        if t.state == "finished" then finished[#finished + 1] = t end
      end
      if #finished == 0 then fail("herdrex: no finished hc terminals to remove") end
      local items = {}
      for _, t in ipairs(finished) do items[#items + 1] = hc_term_item(t) end
      if #finished > 1 then
        items[#items + 1] = {
          id = ":all",
          title = "All finished terminals (hc prune)",
          subtitle = tostring(#finished) .. " finished",
          icon = "gear",
        }
      end
      local id, why = rex.ui.pick({ title = "Remove which finished terminal?", items = items })
      if id == nil then
        if why == "cancelled" then return nil end
        fail("herdrex: no answer (" .. tostring(why) .. ")")
      end
      if id == ":all" then
        return hc_prune(ctx, { pid = b.pid }, "confirmed")
      end
      target = id
    end
    local res = run_hc_json(b.pid, "rm", nil, { target }, 20)
    return { pid = b.pid, removed = res.removed or {} }
  end

  local function hc_ls(ctx, args, interactive)
    args = args or {}
    local include_all = (args.all == true)
    local b = pick_hc_bridge(args, include_all and "List all terminals on which hc bridge?" or "List live terminals on which hc bridge?")
    if b == nil then return nil end
    local flags = include_all and { "--all" } or nil
    local res = run_hc_json(b.pid, "ls", flags, nil, 20)
    local terms = res.terminals or {}
    local hidden = tonumber(res.hidden_finished) or 0
    local show_ui = interactive or (ctx and (ctx.origin == "key" or ctx.origin == "palette"))
    if show_ui then
      local items = {}
      local finished_count = 0
      for _, t in ipairs(terms) do
        if t.state == "finished" then finished_count = finished_count + 1 end
        items[#items + 1] = hc_term_item(t)
      end
      if not include_all and hidden > 0 then
        items[#items + 1] = {
          id = ":all",
          title = "Show finished terminals (hc ls --all)…",
          subtitle = tostring(hidden) .. " finished",
          icon = "gear",
        }
      end
      if include_all and finished_count > 0 then
        items[#items + 1] = {
          id = ":prune",
          title = "Prune all finished terminals (hc prune)",
          subtitle = tostring(finished_count) .. " finished",
          icon = "gear",
        }
      end
      if #items == 0 then
        items[#items + 1] = {
          id = ":none",
          title = include_all and "No terminals" or "No live terminals",
          subtitle = what(b),
          icon = "terminal",
        }
      end
      local title = (include_all and "hc ls --all · " or "hc ls · ") .. tostring(#terms) .. (include_all and " total" or " live")
      local id, why = rex.ui.pick({ title = title, items = items })
      if id == nil then
        if why == "cancelled" then
          return { pid = b.pid, terminals = terms, hidden_finished = hidden }
        end
        fail("herdrex: no answer (" .. tostring(why) .. ")")
      end
      if id == ":all" then
        return hc_ls(ctx, { pid = b.pid, all = true }, true)
      end
      if id == ":prune" then
        return hc_prune(ctx, { pid = b.pid }, "prompt")
      end
      for _, t in ipairs(terms) do
        if t.address == id then
          if t.state == "finished" then
            local act = rex.ui.pick({
              title = t.address,
              items = {
                { id = "rm", title = "Remove finished terminal (hc rm)", subtitle = t.address, icon = "gear" },
                { id = "done", title = "Done", icon = "star" },
              },
            })
            if act == "rm" then
              return hc_rm(ctx, { pid = b.pid, terminal = t.address })
            end
          else
            local focus_flags = {}
            if ctx and type(ctx.client_id) == "string" and ctx.client_id ~= "" then
              local ok, info = pcall(rex.client.inspect, { client_id = ctx.client_id })
              local lbl = ok and type(info) == "table" and type(info.client) == "table"
                and type(info.client.info) == "table" and info.client.info.label
              if type(lbl) == "string" and lbl ~= "" then
                focus_flags[#focus_flags + 1] = "--client-label"
                focus_flags[#focus_flags + 1] = lbl
              end
            end
            local loc = run_hc_json(b.pid, "focus", focus_flags, { t.address }, 20)
            if loc.app_connected == false then
              served(ctx, {
                pid = b.pid,
                urls = { loc.url or url_of(b) },
                backend = b.backend,
                herdr_socket = b.herdr_socket,
                temporary = b.temporary,
              }, true)
            end
            return {
              pid = b.pid,
              selected = t.address,
              session_id = loc.session_id,
              window_id = loc.window_id,
              block_id = loc.block_id,
              selected_in_app = loc.selected_in_app,
            }
          end
        end
      end
    end
    return { pid = b.pid, terminals = terms, hidden_finished = hidden }
  end

  local function list(ctx)
    local list = bridges()
    if #list == 0 then
      local choice = rex.ui.pick({ title = "No bridge running", items = {
        { id = "start", title = "Serve Herdr in Rex…", icon = "plus" },
      } })
      if choice == "start" then return start(ctx, {}) end
      return nil
    end
    local items = {}
    for _, x in ipairs(list) do items[#items + 1] = item(x) end
    items[#items + 1] = { id = "start", title = "Serve another Herdr…", icon = "plus" }
    local id, why = rex.ui.pick({ title = "Running bridges", items = items })
    if id == nil then
      if why == "cancelled" then return nil end
      fail("herdrex: no answer (" .. tostring(why) .. ")")
    end
    if id == "start" then return start(ctx, {}) end
    local b
    for _, x in ipairs(list) do
      if tostring(x.pid) == id then b = x end
    end
    if b == nil then return nil end
    local tui_title = "Open Herdr TUI in a floating pane"
    if b.backend == "hc" then
      tui_title = "Open hc TUI in a floating pane"
    elseif b.backend == "tmux" then
      tui_title = "Open tmux in a floating pane"
    end
    local bridge_items = {}
    if has_local_tui(b) then
      bridge_items[#bridge_items + 1] = { id = "tui", title = tui_title, subtitle = what(b), icon = "terminal" }
    end
    if b.backend == "hc" and (not b.ssh_host or b.ssh_host == "") then
      bridge_items[#bridge_items + 1] = { id = "hc_ls", title = "hc ls", subtitle = "List live terminals", icon = "terminal" }
      bridge_items[#bridge_items + 1] = { id = "hc_ls_all", title = "hc ls --all", subtitle = "List live and finished terminals", icon = "terminal" }
      bridge_items[#bridge_items + 1] = { id = "hc_rm", title = "hc rm…", subtitle = "Remove a finished terminal", icon = "gear" }
      bridge_items[#bridge_items + 1] = { id = "hc_prune", title = "hc prune", subtitle = "Remove all finished terminals", icon = "gear" }
    end
    bridge_items[#bridge_items + 1] = { id = "add", title = "Add as remote host…", subtitle = url_of(b), icon = "plus" }
    if b.daemon == true and not b.temporary and not b.owns_server then
      bridge_items[#bridge_items + 1] = { id = "restart", title = "Restart bridge", subtitle = "pid " .. b.pid, icon = "gear" }
    end
    bridge_items[#bridge_items + 1] = { id = "stop", title = "Stop bridge", subtitle = "pid " .. b.pid, icon = "gear" }
    local choice = rex.ui.pick({
      title = url_of(b),
      items = bridge_items,
    })
    if choice == "tui" then return tui(ctx, { pid = b.pid }) end
    if choice == "hc_ls" then return hc_ls(ctx, { pid = b.pid, all = false }, true) end
    if choice == "hc_ls_all" then return hc_ls(ctx, { pid = b.pid, all = true }, true) end
    if choice == "hc_rm" then return hc_rm(ctx, { pid = b.pid }) end
    if choice == "hc_prune" then return hc_prune(ctx, { pid = b.pid }, "prompt") end
    if choice == "add" then pcall(rex.client.queue, "client.host.add") end
    if choice == "restart" then
      local r = herdrex({ "restart", "--wait", "10s", tostring(b.pid) }, 35)
      if not r.ok then
        fail("herdrex restart: " .. trim(r.stderr .. "\n" .. r.stdout))
      end
      return { restarted = tostring(b.pid) }
    end
    if choice == "stop" then return stop(ctx, { pid = b.pid }) end
    return nil
  end

  rex.action({
    name = "herdrex_start",
    title = action_title("Serve Herdr in Rex…"),
    description = "Start a herdrex bridge on this host for Herdr, herdr-core (hc), a temporary instance, or Herdr over SSH.",
    category = CATEGORY,
    keywords = KW .. "herdr hc herdr-core bridge host serve start ssh",
    args = { source = "string?", host = "string?" },
    run = function(ctx, args) return start(ctx, args) end,
  })
  rex.action({
    name = "herdrex_list",
    title = action_title("Running Bridges"),
    description = "List the herdrex bridges running on this host, and open their TUI, run quick hc terminal actions, add as a host, or stop one.",
    category = CATEGORY,
    keywords = KW .. "herdr hc herdr-core bridge host list status",
    run = function(ctx, args) return list(ctx, args) end,
  })
  rex.action({
    name = "herdrex_stop",
    title = action_title("Stop a Bridge…"),
    description = "Stop one or all herdrex bridges running on this host. Any temporary Herdr or hc it started stops with it.",
    category = CATEGORY,
    keywords = KW .. "herdr hc herdr-core bridge host stop kill",
    args = { pid = "integer?", all = "boolean?" },
    run = function(ctx, args) return stop(ctx, args) end,
  })
  rex.action({
    name = "herdrex_herdr_tui",
    title = action_title("Open Herdr TUI in a Floating Pane"),
    description = "Run Herdr's or hc's TUI in a floating pane, attached to a bridge's target or to this host's default Herdr.",
    category = CATEGORY,
    keywords = KW .. "herdr hc herdr-core tui float floating pane",
    args = { pid = "integer?" },
    run = function(ctx, args) return tui(ctx, args) end,
  })
  rex.action({
    name = "herdrex_hc_ls",
    title = action_title("hc ls"),
    description = "List live terminals on a running herdrex hc bridge (pass all=true to include finished terminals).",
    category = CATEGORY,
    keywords = KW .. "hc herdr-core ls list terminals live",
    args = { pid = "integer?", all = "boolean?" },
    run = function(ctx, args) return hc_ls(ctx, args) end,
  })
  rex.action({
    name = "herdrex_hc_ls_all",
    title = action_title("hc ls --all"),
    description = "List live and finished terminals on a running herdrex hc bridge.",
    category = CATEGORY,
    keywords = KW .. "hc herdr-core ls list all finished exited terminals",
    args = { pid = "integer?" },
    run = function(ctx, args)
      local next_args = {}
      if type(args) == "table" then
        for k, v in pairs(args) do next_args[k] = v end
      end
      next_args.all = true
      return hc_ls(ctx, next_args)
    end,
  })
  rex.action({
    name = "herdrex_hc_rm",
    title = action_title("hc rm…"),
    description = "Remove a finished terminal from a running herdrex hc bridge.",
    category = CATEGORY,
    keywords = KW .. "hc herdr-core rm remove delete finished exited terminal",
    args = { pid = "integer?", terminal = "string?" },
    run = function(ctx, args) return hc_rm(ctx, args) end,
  })
  rex.action({
    name = "herdrex_hc_prune",
    title = action_title("hc prune"),
    description = "Remove all finished terminals from a running herdrex hc bridge.",
    category = CATEGORY,
    keywords = KW .. "hc herdr-core prune clean clear rm exited finished terminals",
    args = { pid = "integer?" },
    run = function(ctx, args) return hc_prune(ctx, args) end,
  })

  if opts.key then rex.bind(opts.key, "herdrex_list") end
end

return M
