package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/viewer"
)

// viewItems resolves what a viewer shows and which item it shows first from
// its command line: the items session.open_items left beside its control
// socket, or else the paths given. A person running view directly names
// relative paths, which are made absolute; the bridge sends Rex's paths as
// they came, and the viewer shows why one that is not absolute cannot be
// opened.
func viewItems(args []string, control string, index int, indexSet bool) ([]viewer.Item, int, error) {
	if control != "" {
		manifest := backend.OpenItemsFile(control)
		switch data, err := os.ReadFile(manifest); {
		case err == nil:
			os.Remove(manifest)
			var m backend.ViewerManifest
			if err := json.Unmarshal(data, &m); err != nil {
				return nil, 0, err
			}
			if !indexSet {
				index = m.Index
			}
			return m.Items, index, nil
		case !os.IsNotExist(err):
			return nil, 0, err
		}
	}
	var items []viewer.Item
	for _, a := range args {
		p := a
		if control == "" {
			var err error
			if p, err = filepath.Abs(a); err != nil {
				return nil, 0, err
			}
		}
		kind := "file"
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			kind = "directory"
		}
		items = append(items, viewer.Item{Kind: kind, Path: p})
	}
	return items, index, nil
}

// viewCommand is the program a viewer block runs: it shows files in the
// terminal it runs in, as Rex's com.superlogical.viewer.file block does.
// The bridge starts it; a person can too.
func viewCommand() *cobra.Command {
	var control string
	var index int
	cmd := &cobra.Command{
		Use:   "view [FILE...]",
		Short: "Show files, folders and archives in this terminal",
		Long: `Show files in this terminal, as Rex's viewer block does: text, JSON, CSV
and TSV tables, hex, folders and zip, tar and tar.gz archives.

] and [ step through the files or a folder's entries, tab and x change the
view, i shows details, and q or escape closes it. With no FILE it waits for
the bridge to send one on --control.`,
		Args:   cobra.ArbitraryArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			items, index, err := viewItems(args, control, index, cmd.Flags().Changed("index"))
			if err != nil {
				return err
			}
			if index < 0 || len(items) > 0 && index >= len(items) {
				return fmt.Errorf("--index %d is outside the %d files", index, len(items))
			}
			tty, err := viewer.OpenTTY()
			if err != nil {
				return fmt.Errorf("the viewer needs a terminal: %w", err)
			}
			defer tty.Restore()
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			return viewer.Run(ctx, tty, items, index, control)
		},
	}
	cmd.Flags().StringVar(&control, "control", "", "answer viewer.open on the Unix socket `PATH`")
	cmd.Flags().IntVar(&index, "index", 0, "show the FILE at `N` first, counting from 0")
	return cmd
}
