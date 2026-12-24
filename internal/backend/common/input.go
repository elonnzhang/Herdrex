package common

import (
	"context"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

// TerminalInput sends text, pastes and key presses through the
// implementation's TerminalWrite. Text and keys next to each other go in one
// write. Each paste goes as a bracketed paste of its own, which every
// backend's TerminalWrite delivers as the program asked: with the markers
// when it turned on bracketed paste, without them otherwise. Keys are
// encoded as legacy xterm sequences, not for a program's keyboard protocol.
//
// The backends have no single write for a paste and the text around it, so
// unlike native Rex the parts may take several writes. Calls through Herdrex
// do not interleave, but input from elsewhere, such as a Herdr client, can
// land between them. Every part is checked before anything is sent.
func (c *Common) TerminalInput(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalInputParams) (*api.TerminalInputResult, error) {
	var writes []string
	var run strings.Builder
	for _, part := range p.Parts {
		n := 0
		for _, set := range []bool{part.Text != nil, part.Paste != nil, part.Key != nil} {
			if set {
				n++
			}
		}
		if n != 1 {
			return nil, badRequest("each part must have exactly one of text, paste or key")
		}
		switch {
		case part.Text != nil:
			run.WriteString(*part.Text)
		case part.Key != nil:
			seq := termcodec.EncodeKeyChord(*part.Key)
			if len(seq) == 0 {
				return nil, badRequest("unknown key " + `"` + *part.Key + `"`)
			}
			run.Write(seq)
		default:
			if run.Len() > 0 {
				writes = append(writes, run.String())
				run.Reset()
			}
			writes = append(writes, termcodec.PasteStart+termcodec.SanitizePasteText(*part.Paste)+termcodec.PasteEnd)
		}
	}
	if run.Len() > 0 {
		writes = append(writes, run.String())
	}

	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	var total int64
	for _, data := range writes {
		res, err := c.Self.TerminalWrite(ctx, cl, t, &api.TerminalWriteParams{Data: data})
		if err != nil {
			return nil, err
		}
		total += res.BytesWritten
	}
	return &api.TerminalInputResult{BytesWritten: total}, nil
}
