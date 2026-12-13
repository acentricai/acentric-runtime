package kit

import "testing"

func TestAudioLimits(t *testing.T) {
	for _, mt := range []string{"audio/wav", "audio/mpeg", "audio/mp4", "audio/webm", "audio/ogg"} {
		maxBytes := ((50 << 20) - len("data:;base64,") - len(mt)) / 4 * 3
		if ValidateAudio(mt, 0, maxBytes) != nil || ValidateAudio(mt, 0, maxBytes+1) == nil || ValidateAudio(mt, 8000, 2) == nil {
			t.Errorf("incorrect URL length or sample rate check for %s", mt)
		}
	}
	const twentyMinutes = 8000 * 2 * 60 * 20
	for _, tc := range []struct {
		rate, size int
		ok         bool
	}{
		{7999, 2, false}, {8000, twentyMinutes, true}, {8000, twentyMinutes + 2, false},
		{48000, 2, true}, {48001, 2, false}, {16000, 1, false}, {16000, 0, false},
	} {
		if err := ValidateAudio("audio/pcm", tc.rate, tc.size); (err == nil) != tc.ok {
			t.Errorf("ValidateAudio(%d, %d) = %v", tc.rate, tc.size, err)
		}
	}
	for _, bad := range []string{"", "data:audio/wav;base64,AAA=", "AA\nA=", "AAB=", "@@@"} {
		if _, err := DecodeAudio("audio/wav", 0, bad); err == nil {
			t.Errorf("accepted invalid base64 %q", bad)
		}
	}
}
