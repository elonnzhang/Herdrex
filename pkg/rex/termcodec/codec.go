// Package termcodec provides strongly-typed codecs between Rex terminal
// events and VT/xterm PTY byte streams.
//
// Input encoding (Rex -> PTY):
//   - KeyEvent / KeyEventFromAPI / EncodeKey / EncodeKeyChord
//   - MouseEvent / EncodeMouse / WheelEvent / EncodeWheel
//   - PasteStart / PasteEnd / SanitizePasteText / EncodePasteFor / UnwrapBracketedPaste
//   - EncodeBlockEvent (dispatches api.Event payloads for block.event)
//
// Output decoding & formatting (PTY -> Rex):
//   - MouseModes / MouseMode / MouseModeOf (DECSET 1000/1002/1003/1006/2004 tracking)
//   - OSC52Parser / DecodeOSC52Base64 (streaming OSC 52 clipboard extraction)
//   - TrimTrailingSpaces / StripANSI / ANSIToHTML (com.superlogical.terminal.format)
package termcodec
