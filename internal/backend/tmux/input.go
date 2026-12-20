package tmux

import "bytes"

// osc7501Parser picks the payloads of the OSC 7501 sequences (ESC ] 7501 ;
// payload BEL or ST) that programs report their status and query the
// terminal with out of a stream of output. programstatus.Parse reads them.
type osc7501Parser struct{ buf []byte }

// maxOSC7501 is the longest payload kept: a report with a msg of
// programstatus.MaxMessageBytes and a title of MaxTitleBytes, in base64, and
// its other fields.
const maxOSC7501 = 4096

func (p *osc7501Parser) feed(data []byte) []string {
	const start = "\x1b]7501;"
	p.buf = append(p.buf, data...)
	var out []string
	for {
		i := bytes.Index(p.buf, []byte(start))
		if i < 0 {
			// Keep what may be the start of a sequence.
			keep := 0
			for n := min(len(start)-1, len(p.buf)); n > 0; n-- {
				if bytes.HasPrefix([]byte(start), p.buf[len(p.buf)-n:]) {
					keep = n
					break
				}
			}
			p.buf = append(p.buf[:0], p.buf[len(p.buf)-keep:]...)
			return out
		}
		rest := p.buf[i+len(start):]
		j := bytes.IndexAny(rest, "\x07\x1b")
		if j < 0 {
			if len(rest) > maxOSC7501 {
				p.buf = p.buf[:0]
			} else {
				p.buf = append(p.buf[:0], p.buf[i:]...)
			}
			return out
		}
		used := j + 1
		if rest[j] == 0x1b {
			if j+1 >= len(rest) {
				p.buf = append(p.buf[:0], p.buf[i:]...)
				return out
			}
			if rest[j+1] != '\\' {
				p.buf = append(p.buf[:0], rest[j:]...)
				continue
			}
			used = j + 2
		}
		if j <= maxOSC7501 {
			out = append(out, string(rest[:j]))
		}
		p.buf = append(p.buf[:0], rest[used:]...)
	}
}
