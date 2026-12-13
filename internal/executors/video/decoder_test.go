package video

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestFramePlan(t *testing.T) {
	m := protocol.VideoMetadata{Width: 96, Height: 64}
	for _, tc := range []struct {
		options string
		seconds float64
		count   int
	}{
		{`{"fps":60}`, 2, 120},
		{`{"fps":60}`, 2.01, 0},
		{`{"fps":0}`, 1, 0},
		{`{"fps":61}`, 0.25, 0},
		{`{"fps":2.5}`, 1, 3},
		{`{"fps":1,"crop":{"width":96,"height":64,"x":1,"y":0}}`, 1, 0},
		{`{"fps":1,"crop":{"width":32,"height":48,"x":-1,"y":0}}`, 1, 0},
		{`{"fps":1,"size":{"width":3000,"height":2000}}`, 1, 0},
		{`{"fps":1,"size":{"width":4294967295,"height":4294967295}}`, 1, 0},
	} {
		var f protocol.VideoFrames
		if err := json.Unmarshal([]byte(tc.options), &f); err != nil {
			t.Fatal(err)
		}
		_, n, ok := framePlan(m, &f, 0, tc.seconds)
		if n != tc.count || ok != (tc.count > 0) {
			t.Fatalf("plan %s: got %d %t", tc.options, n, ok)
		}
	}
}

func TestSilentWebM(t *testing.T) {
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip("needs FFmpeg")
		}
	}
	file := filepath.Join(t.TempDir(), "silent.webm")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=red:size=96x64:rate=10:duration=1", "-c:v", "libvpx", file).CombinedOutput(); err != nil {
		t.Fatalf("WebM fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	d := Decoder{}
	var r protocol.VideoRequest
	if err := json.Unmarshal([]byte(`{"mediaType":"video/webm","start_seconds":0.5,"end_seconds":2,"modalities":["audio","frames"],"frames":{"fps":4}}`), &r); err != nil {
		t.Fatal(err)
	}
	out := d.Decode(t.Context(), data, r, false)
	if out.Audio != nil || len(out.Frames) != 2 || out.Frames[1].Seconds != 0.75 {
		t.Fatalf("silent read past EOF: %d %s", len(out.Frames), out.Diagnostic)
	}
	r.Modalities = []string{"audio"}
	if d.Decode(t.Context(), data, r, false).Diagnostic == "" {
		t.Fatal("expected diagnostic for silent audio")
	}
	for _, raw := range [][]byte{[]byte("file:///private"), nil} {
		result := d.Decode(t.Context(), raw, r, true)
		if result.Diagnostic == "" || strings.Contains(result.Diagnostic, "/") {
			t.Fatalf("unsafe diagnostic %q", result.Diagnostic)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if d.Decode(ctx, data, r, true).Diagnostic == "" {
		t.Fatal("cancelled probe succeeded")
	}
}

func TestWAVHeader(t *testing.T) {
	data := wav(make([]byte, 48000))
	if len(data) != 48044 || binary.LittleEndian.Uint32(data[4:]) != 48036 || binary.LittleEndian.Uint32(data[24:]) != 24000 || binary.LittleEndian.Uint32(data[40:]) != 48000 {
		t.Fatal("invalid WAV header")
	}
}
