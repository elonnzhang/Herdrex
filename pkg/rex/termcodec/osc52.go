package termcodec

import (
	"bytes"
	"encoding/base64"
	"strings"
)

const (
	maxOSC52Payload = 6 << 20 // covers > 4 MiB decoded base64 without unbounded growth
	maxOSC52SelLen  = 64
)

type osc52State uint8

const (
	oscIdle osc52State = iota
	oscEsc
	oscBracket
	osc5
	osc52
	oscSel
	oscPayload
	oscPayloadEsc
	oscOverflow
	oscOverflowEsc
)

// OSC52Parser extracts OSC 52 clipboard payloads (\x1b]52;<sel>;<b64>(\x07|\x1b\\))
// from a streaming byte feed across arbitrary chunk boundaries.
type OSC52Parser struct {
	state  osc52State
	selLen int
	buf    []byte
}

func (p *OSC52Parser) resetBuf() {
	if cap(p.buf) > 64<<10 {
		p.buf = nil
	} else {
		p.buf = p.buf[:0]
	}
}

func (p *OSC52Parser) Feed(data []byte) []string {
	var out []string
	for i := 0; i < len(data); i++ {
		if p.state == oscIdle {
			idx := bytes.IndexByte(data[i:], 0x1b)
			if idx < 0 {
				break
			}
			i += idx
			p.state = oscEsc
			continue
		}
		c := data[i]
		switch p.state {
		case oscEsc:
			switch c {
			case ']':
				p.state = oscBracket
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case oscBracket:
			switch c {
			case '5':
				p.state = osc5
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case osc5:
			switch c {
			case '2':
				p.state = osc52
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case osc52:
			switch c {
			case ';':
				p.state = oscSel
				p.selLen = 0
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case oscSel:
			switch {
			case c == ';':
				p.state = oscPayload
				p.resetBuf()
			case c == 0x1b:
				p.state = oscEsc
			case c == 0x07 || c == 0x18 || c == 0x1a || p.selLen >= maxOSC52SelLen:
				p.state = oscIdle
			default:
				p.selLen++
			}
		case oscPayload:
			switch c {
			case 0x07:
				out = append(out, string(p.buf))
				p.resetBuf()
				p.state = oscIdle
			case 0x1b:
				p.state = oscPayloadEsc
			case 0x18, 0x1a:
				p.resetBuf()
				p.state = oscIdle
			default:
				if len(p.buf) < maxOSC52Payload {
					p.buf = append(p.buf, c)
				} else {
					p.resetBuf()
					p.state = oscOverflow
				}
			}
		case oscPayloadEsc:
			if c == '\\' {
				out = append(out, string(p.buf))
				p.resetBuf()
				p.state = oscIdle
				continue
			}
			p.resetBuf()
			switch c {
			case ']':
				p.state = oscBracket
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		case oscOverflow:
			switch c {
			case 0x07, 0x18, 0x1a:
				p.state = oscIdle
			case 0x1b:
				p.state = oscOverflowEsc
			}
		case oscOverflowEsc:
			if c == '\\' {
				p.state = oscIdle
				continue
			}
			switch c {
			case ']':
				p.state = oscBracket
			case 0x1b:
				p.state = oscEsc
			default:
				p.state = oscIdle
			}
		}
	}
	return out
}

// DecodeOSC52Base64 decodes an OSC 52 base64 payload, accepting both standard
// padded and unpadded base64.
func DecodeOSC52Base64(b64 string) ([]byte, error) {
	if b64 == "" {
		return nil, nil
	}
	if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
		return raw, nil
	}
	if !strings.ContainsRune(b64, '=') {
		return base64.RawStdEncoding.DecodeString(b64)
	}
	return nil, base64.CorruptInputError(0)
}
