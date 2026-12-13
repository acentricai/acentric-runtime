package kit

import (
	"encoding/base64"
	"errors"
	"strings"
)

// ValidateAudio checks the actual byte count, never the caller's claimed blob size.
// Container duration and decompressed size require the provider's decoder.
func ValidateAudio(mediaType string, sampleRate, size int) error {
	if size <= 0 {
		return errors.New("audio is empty")
	}
	switch mediaType {
	case "audio/pcm":
		if sampleRate < 8000 || sampleRate > 48000 {
			return errors.New("PCM sampleRate must be 8000 to 48000 Hz")
		}
		if size%2 != 0 || size > sampleRate*2*20*60 {
			return errors.New("PCM must contain whole 16-bit mono samples and last at most 20 minutes")
		}
	case "audio/wav", "audio/mpeg", "audio/mp4", "audio/webm", "audio/ogg":
		if sampleRate != 0 {
			return errors.New("only raw PCM audio takes sampleRate")
		}
	default:
		return errors.New("unsupported audio media type")
	}
	if base64.StdEncoding.EncodedLen(size)+len("data:;base64,")+len(mediaType) > 50<<20 {
		return errors.New("inline audio exceeds 50 MiB including the data URL")
	}
	return nil
}

// DecodeAudio accepts the base64 payload alone, without URL prefixes or line breaks.
func DecodeAudio(mediaType string, sampleRate int, data string) ([]byte, error) {
	return decodeRecording(mediaType, sampleRate, data, ValidateAudio)
}

func ValidateVideo(mediaType string, sampleRate, size int) error {
	if (mediaType != "video/mp4" && mediaType != "video/webm") || sampleRate != 0 {
		return errors.New("expected an MP4 or WebM video without a sample rate")
	}
	if size <= 0 || base64.StdEncoding.EncodedLen(size) > 50<<20 {
		return errors.New("expected nonempty video up to 50 MiB base64")
	}
	return nil
}

func DecodeVideo(mediaType string, sampleRate int, data string) ([]byte, error) {
	return decodeRecording(mediaType, sampleRate, data, ValidateVideo)
}

func decodeRecording(mediaType string, sampleRate int, data string, validate func(string, int, int) error) ([]byte, error) {
	if len(data) > 50<<20 || strings.ContainsAny(data, "\r\n") {
		return nil, errors.New("expected inline base64 media up to 50 MiB")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(data)
	if err != nil {
		return nil, errors.New("invalid base64 media")
	}
	if err := validate(mediaType, sampleRate, len(raw)); err != nil {
		return nil, err
	}
	return raw, nil
}
