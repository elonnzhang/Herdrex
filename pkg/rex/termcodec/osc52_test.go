package termcodec

import (
	"slices"
	"testing"
)

func TestOSC52ParserAndDecode(t *testing.T) {
	var p OSC52Parser
	// Split an OSC 52 sequence across arbitrary chunk boundaries (BEL and ST terminators).
	var got []string
	for _, chunk := range []string{
		"noise\x1b]52;c;aGVs",
		"bG8=\x07mid\x1b]52;p;d29ybGQ\x1b",
		"\\tail",
	} {
		got = append(got, p.Feed([]byte(chunk))...)
	}
	want := []string{"aGVsbG8=", "d29ybGQ"}
	if !slices.Equal(got, want) {
		t.Fatalf("Feed = %v, want %v", got, want)
	}

	// Decode both padded and unpadded base64.
	b1, err := DecodeOSC52Base64("aGVsbG8=")
	if err != nil || string(b1) != "hello" {
		t.Fatalf("DecodeOSC52Base64(padded) = %q, %v", b1, err)
	}
	b2, err := DecodeOSC52Base64("d29ybGQ")
	if err != nil || string(b2) != "world" {
		t.Fatalf("DecodeOSC52Base64(unpadded) = %q, %v", b2, err)
	}
	if _, err := DecodeOSC52Base64("not=valid=base64"); err == nil {
		t.Fatal("expected error for corrupt base64")
	}
}
