package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	herdrexplugin "github.com/elonnzhang/herdrex/plugin"
)

const (
	pluginBegin = "-- >>> herdrex >>>"
	pluginEnd   = "-- <<< herdrex <<<"
)

// pluginBlock is the part of init.lua that loads the plugin at path with
// herdrex at bin. Including a hash of the embedded plugin source ensures
// init.lua's SHA-256 changes whenever plugin/init.lua changes, so Rex.app
// refreshes its cached keymap on `rex config reload` even though `dofile` is
// not tracked by Rex's module hasher.
func pluginBlock(path, bin, key, prefix string, hasPrefix bool) string {
	setup := fmt.Sprintf("{ bin = %s", luaString(bin))
	if key != "" {
		setup += fmt.Sprintf(", key = %s", luaString(key))
	}
	if hasPrefix || prefix != "" {
		setup += fmt.Sprintf(", prefix = %s", luaString(prefix))
	}
	setup += " }"
	sum := sha256.Sum256(herdrexplugin.Rex)
	return pluginBegin + "\n" +
		"-- Managed by `herdrex rex install`; `herdrex rex uninstall` removes it.\n" +
		fmt.Sprintf("-- plugin: %x\n", sum[:8]) +
		fmt.Sprintf("dofile(%s).setup(%s)\n", luaString(path), setup) +
		pluginEnd + "\n"
}

// luaString quotes s as a Lua string literal.
func luaString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\%03d`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// withBlock is config with the herdrex block replaced by block, or added at
// the end when it has none. block "" removes it. It fails on a block that
// begins but never ends, rather than guess what to keep.
func withBlock(config, block string) (string, error) {
	start := strings.Index(config, pluginBegin)
	if start < 0 {
		if block == "" {
			return config, nil
		}
		if config != "" && !strings.HasSuffix(config, "\n") {
			config += "\n"
		}
		if config != "" {
			config += "\n"
		}
		return config + block, nil
	}
	marker := "\n" + pluginEnd
	searchFrom := start + len(pluginBegin)
	end := -1
	for searchFrom < len(config) {
		idx := strings.Index(config[searchFrom:], marker)
		if idx < 0 {
			break
		}
		after := searchFrom + idx + len(marker)
		if after == len(config) || config[after] == '\n' {
			end = after
			if end < len(config) && config[end] == '\n' {
				end++
			}
			break
		}
		searchFrom = searchFrom + idx + 1
	}
	if end < 0 {
		return "", fmt.Errorf("init.lua has %q without %q; fix it by hand", pluginBegin, pluginEnd)
	}
	out := config[:start] + block + config[end:]
	if block == "" { // leave no blank line where the block was
		out = strings.Replace(out, "\n\n\n", "\n\n", 1)
	}
	return out, nil
}

// localRexEnv drops the REX_ target variables a Rex terminal sets, so rex
// talks to this machine's own server instead of the session's remote host.
func localRexEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "REX_SERVER="),
			strings.HasPrefix(kv, "REX_CLIENT="),
			strings.HasPrefix(kv, "REX_SESSION="),
			strings.HasPrefix(kv, "REX_BLOCK="):
			continue
		}
		out = append(out, kv)
	}
	return out
}

// rexConfigFile is the init.lua the Rex server reads: the path its keymap
// reports, else REX_CONFIG, else $XDG_CONFIG_HOME/rex/init.lua or
// ~/.config/rex/init.lua.
func rexConfigFile(ctx context.Context) (string, error) {
	if rex, err := rexBin(); err == nil {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, rex, "--autostart=false", "keymap", "--json")
		c.Env = localRexEnv()
		out, err := c.Output()
		var km struct {
			Config struct {
				Path string `json:"path"`
			} `json:"config"`
		}
		if err == nil && json.Unmarshal(out, &km) == nil && filepath.IsAbs(km.Config.Path) {
			return km.Config.Path, nil
		}
	}
	if cfg := os.Getenv("REX_CONFIG"); cfg != "" {
		return filepath.Abs(cfg)
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" && runtime.GOOS == "windows" {
		if d, err := os.UserConfigDir(); err == nil && d != "" {
			dir = d
		}
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "rex", "init.lua"), nil
}

// installedBin is the herdrex the plugin runs: this one, by the path on
// PATH when that is the same file, so a Homebrew upgrade, which replaces the
// Cellar path, keeps working.
func installedBin() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := exec.LookPath("herdrex"); err == nil {
		if abs, err := filepath.Abs(p); err == nil && sameFile(abs, exe) {
			return abs, nil
		}
	}
	return exe, nil
}

func sameFile(a, b string) bool {
	ia, err1 := os.Stat(a)
	ib, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(ia, ib)
}

// writeFile replaces path with data, through a temporary file in the same
// directory, keeping path's mode when it exists.
func writeFile(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp.Name(), mode)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// reloadRex asks the Rex server to read its config again. It reports what
// went wrong instead of failing: the files are already in place. When no local
// Rex server runs, it checks file offline instead of starting one.
func reloadRex(ctx context.Context, cmd *cobra.Command, file string) {
	rex, err := rexBin()
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "herdrex: %v; run `rex config reload` yourself\n", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	env := localRexEnv()
	c := exec.CommandContext(ctx, rex, "--autostart=false", "config", "reload")
	c.Env = env
	out, err := c.CombinedOutput()
	if err == nil {
		fmt.Fprintf(cmd.OutOrStdout(), "reloaded the Rex config\n%s", out)
		return
	}
	if bytes.Contains(out, []byte("no Rex server is running")) {
		chk := exec.CommandContext(ctx, rex, "--autostart=false", "config", "check", file)
		chk.Env = env
		if cout, cerr := chk.CombinedOutput(); cerr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "herdrex: rex config check: %v\n%s", cerr, cout)
			return
		}
		fmt.Fprintf(cmd.OutOrStdout(), "checked %s (no local Rex server is running)\n", file)
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "herdrex: rex config reload: %v\n%s", err, out)
}

func rexCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rex",
		Short: "Install or remove the Rex plugin, or run hc helper commands for Rex",
		Long: `rex installs the herdrex plugin into Rex's config and provides helper subcommands (such as ` + "`herdrex rex hc`" + `) used by the plugin and CLI.

Installing the plugin adds these actions to Rex's command palette, in the herdrex category (searchable by hix, hx, hrx, or herdrex):

  hix: Serve Herdr in Rex…           start a bridge for this Mac's Herdr, a new Herdr, hc, or one over SSH
  hix: Running Bridges               list the bridges on this Mac; add, stop or open one
  hix: Stop a Bridge…                stop one or all of them
  hix: Open Herdr TUI in a Floating Pane
                                     Herdr's, hc's or tmux's own TUI, attached to a bridge, in a session on this Mac;
                                     over SSH, only a Herdr bridge, through its forwarded socket
  hix: hc ls                         list live terminals on a running herdrex hc bridge
  hix: hc ls --all                   list live and finished terminals on a running herdrex hc bridge
  hix: hc rm…                        remove a finished terminal on a running herdrex hc bridge
  hix: hc prune                      remove all finished terminals on a running herdrex hc bridge

The actions run herdrex ls, herdrex stop, herdrex --daemon and herdrex rex hc on this Mac.`,
	}
	var config, key, prefix string
	var noReload bool
	install := &cobra.Command{
		Use:          "install",
		Short:        "Write the plugin and load it from Rex's init.lua",
		Long:         `install writes the plugin to plugins/herdrex/init.lua beside the init.lua the Rex server reads, and adds a block between "` + pluginBegin + `" and "` + pluginEnd + `" to that init.lua that loads it with this herdrex. Running it again replaces both. Then it runs rex config reload.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			file := config
			if file == "" {
				var err error
				if file, err = rexConfigFile(ctx); err != nil {
					return err
				}
			}
			bin, err := installedBin()
			if err != nil {
				return err
			}
			plugin := filepath.Join(filepath.Dir(file), "plugins", "herdrex", "init.lua")
			current, err := os.ReadFile(file)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			next, err := withBlock(string(current), pluginBlock(plugin, bin, key, prefix, cmd.Flags().Changed("prefix")))
			if err != nil {
				return err
			}
			if err := writeFile(plugin, herdrexplugin.Rex); err != nil {
				return err
			}
			if !bytes.Equal(current, []byte(next)) {
				if err := writeFile(file, []byte(next)); err != nil {
					return err
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\nloaded from %s with %s\n", plugin, file, bin)
			if !noReload {
				reloadRex(ctx, cmd, file)
			}
			return nil
		},
	}
	install.Flags().StringVar(&config, "config", "", "the init.lua to change (default: the one the Rex server reads)")
	install.Flags().StringVar(&key, "key", "", "a key for the Running Bridges action, such as alt+cmd+h")
	install.Flags().StringVar(&prefix, "prefix", "", `title prefix for command palette actions (default "hix")`)
	install.Flags().BoolVar(&noReload, "no-reload", false, "do not run rex config reload")
	uninstall := &cobra.Command{
		Use:          "uninstall",
		Short:        "Remove the plugin and its block in Rex's init.lua",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			file := config
			if file == "" {
				var err error
				if file, err = rexConfigFile(ctx); err != nil {
					return err
				}
			}
			current, err := os.ReadFile(file)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			next, err := withBlock(string(current), "")
			if err != nil {
				return err
			}
			if next != string(current) {
				if err := writeFile(file, []byte(next)); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "removed the herdrex block from %s\n", file)
			}
			dir := filepath.Join(filepath.Dir(file), "plugins", "herdrex")
			if err := os.Remove(filepath.Join(dir, "init.lua")); err == nil {
				os.Remove(dir) // only if empty
				fmt.Fprintf(cmd.OutOrStdout(), "removed %s\n", dir)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if !noReload {
				reloadRex(ctx, cmd, file)
			}
			return nil
		},
	}
	uninstall.Flags().StringVar(&config, "config", "", "the init.lua to change (default: the one the Rex server reads)")
	uninstall.Flags().BoolVar(&noReload, "no-reload", false, "do not run rex config reload")
	cmd.AddCommand(install, uninstall, rexHCCommand())
	return cmd
}
