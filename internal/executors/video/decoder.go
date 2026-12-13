// Package video reads local recordings using the server's FFmpeg installation.
package video

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type Decoder struct{}

func problem(message string) protocol.VideoResult { return protocol.VideoResult{Diagnostic: message} }

// Never pass a caller-supplied path, protocol, filter expression or environment
// to FFmpeg. Force the demuxer, disallow network access, and limit output even
// when a recording's metadata is wrong.
func run(ctx context.Context, program string, limit int64, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, program, append([]string{"-v", "error", "-max_alloc", "67108864", "-protocol_whitelist", "file"}, args...)...)
	cmd.Env = []string{"LC_ALL=C"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	if err != nil || int64(len(data)) > limit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("decoder output unavailable or over limit")
	}
	return data, cmd.Wait()
}

func probe(ctx context.Context, format, path string) (protocol.VideoMetadata, bool) {
	raw, err := run(ctx, "ffprobe", 128<<10, "-f", format, "-threads", "1", "-show_entries", "format=duration:stream=width,height,codec_type,avg_frame_rate,r_frame_rate:stream_side_data=rotation", "-of", "json", path)
	var info struct {
		Format  struct{ Duration string }
		Streams []struct {
			Codec         string `json:"codec_type"`
			Width, Height int
			Rate          string                   `json:"avg_frame_rate"`
			Nominal       string                   `json:"r_frame_rate"`
			Side          []struct{ Rotation int } `json:"side_data_list"`
		}
	}
	var m protocol.VideoMetadata
	if err != nil || json.Unmarshal(raw, &info) != nil {
		return m, false
	}
	m.Duration, _ = strconv.ParseFloat(info.Format.Duration, 64)
	for _, s := range info.Streams {
		if s.Codec == "audio" {
			m.HasAudio = true
		}
		if s.Codec != "video" || m.Width != 0 {
			continue
		}
		m.Width, m.Height = s.Width, s.Height
		for _, side := range s.Side {
			if side.Rotation%180 != 0 {
				m.Width, m.Height = m.Height, m.Width
			}
		}
		for _, rate := range []string{s.Rate, s.Nominal} {
			a, b, _ := strings.Cut(rate, "/")
			num, _ := strconv.Atoi(a)
			den, _ := strconv.Atoi(b)
			if num > 0 && den > 0 {
				m.FPS = float64(num) / float64(den)
				break
			}
		}
	}
	return m, m.Width > 0 && m.Width <= 8192 && m.Height > 0 && m.Height <= 8192 && m.Width*m.Height <= 36_000_000 && m.FPS > 0 && m.Duration > 0 && m.Duration <= 86400
}

func decimal(x float64) string { return strconv.FormatFloat(x, 'f', -1, 64) }

func (Decoder) Decode(parent context.Context, data []byte, req protocol.VideoRequest, metadata bool) protocol.VideoResult {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	format := map[string]string{"video/mp4": "mov", "video/webm": "matroska"}[req.MediaType]
	if format == "" {
		return problem("Unsupported video format.")
	}
	file, err := os.CreateTemp("", "acentric-video-*")
	if err != nil {
		return problem("Video storage unavailable.")
	}
	path := file.Name()
	defer os.Remove(path)
	_, err = file.Write(data)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		return problem("Video storage unavailable.")
	}
	m, ok := probe(ctx, format, path)
	if !ok {
		return problem("Cannot inspect this recording. Check the format and decoder availability.")
	}
	if metadata {
		return protocol.VideoResult{Metadata: &m}
	}
	if req.Start == nil || *req.Start < 0 || *req.Start >= m.Duration || req.End <= *req.Start || req.End-*req.Start > 120 {
		return problem("Request an interval within the recording up to 120 seconds.")
	}
	start, end := *req.Start, min(req.End, m.Duration)
	var frames, audio bool
	for _, mod := range req.Modalities {
		switch {
		case mod == "frames" && !frames:
			frames = true
		case mod == "audio" && !audio:
			audio = true
		default:
			return problem("Request frames or audio once each.")
		}
	}
	if !frames && (!audio || !m.HasAudio) {
		return problem("No requested media is available.")
	}
	args := []string{"-nostdin", "-filter_threads", "1", "-threads", "1", "-max_pixels", "36000000", "-f", format, "-ss", decimal(start), "-t", decimal(end - start), "-i", path}
	var res protocol.VideoResult
	if frames {
		filter, count, ok := framePlan(m, req.Frames, start, end)
		if !ok {
			return problem("Use a valid crop, at most 60 fps, 120 frames and 4 megapixels per frame.")
		}
		payload, err := run(ctx, "ffmpeg", 24<<20, append(args, "-map", "0:v:0", "-vf", filter, "-frames:v", strconv.Itoa(count), "-threads", "1", "-c:v", "mjpeg", "-q:v", "3", "-pix_fmt", "yuvj444p", "-f", "image2pipe", "pipe:1")...)
		if err != nil {
			return problem("Cannot extract frames. Request a shorter interval or smaller frames.")
		}
		// FFmpeg's MJPEG encoder emits concatenated JPEGs terminated by EOI.
		for i := 0; i < count; i++ {
			at := bytes.Index(payload, []byte{0xff, 0xd9})
			if at < 0 || !bytes.HasPrefix(payload, []byte{0xff, 0xd8}) {
				return problem("Cannot extract all requested frames.")
			}
			res.Frames = append(res.Frames, protocol.VideoSample{Seconds: start + float64(i)/req.Frames.FPS, Data: payload[:at+2]})
			payload = payload[at+2:]
		}
	}
	if audio && m.HasAudio {
		pcm, err := run(ctx, "ffmpeg", 120*48000, append(args, "-map", "0:a:0", "-t", decimal(end-start), "-ac", "1", "-ar", "24000", "-f", "s16le", "pipe:1")...)
		if err != nil || len(pcm) < 600 {
			return problem("Cannot extract audio. Request at least 12.5 milliseconds of sound.")
		}
		res.Audio = &protocol.VideoSample{Seconds: start, Data: wav(pcm)}
	}
	return res
}

func framePlan(m protocol.VideoMetadata, f *protocol.VideoFrames, start, end float64) (string, int, bool) {
	if f == nil || f.FPS <= 0 || f.FPS > 60 || math.IsNaN(f.FPS) {
		return "", 0, false
	}
	count := int(math.Ceil((end - start) * f.FPS))
	for count > 0 && start+float64(count-1)/f.FPS >= end {
		count--
	}
	if count < 1 || count > 120 {
		return "", 0, false
	}
	w, h := m.Width, m.Height
	filter := "fps=" + decimal(f.FPS) + ":start_time=0:round=up"
	if c := f.Crop; c != nil {
		if c.X < 0 || c.Y < 0 || c.Width < 1 || c.Height < 1 || c.X > w-c.Width || c.Y > h-c.Height {
			return "", 0, false
		}
		w, h = c.Width, c.Height
		filter += fmt.Sprintf(",crop=%d:%d:%d:%d:exact=1", w, h, c.X, c.Y)
	}
	if s := f.Size; s != nil {
		w, h = s.Width, s.Height
		filter += fmt.Sprintf(",scale=%d:%d", w, h)
	}
	if w < 1 || h < 1 || w > 4096 || h > 4096 || w*h > 4_000_000 {
		return "", 0, false
	}
	return filter, count, true
}

// A pipe cannot seek back to fill the RIFF chunk lengths. Wrap the decoded
// mono signed 16-bit, 24 kHz samples once the exact byte count is known.
func wav(pcm []byte) []byte {
	header := []byte("RIFF0000WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\xc0\x5d\x00\x00\x80\xbb\x00\x00\x02\x00\x10\x00data0000")
	binary.LittleEndian.PutUint32(header[4:], uint32(36+len(pcm)))
	binary.LittleEndian.PutUint32(header[40:], uint32(len(pcm)))
	return append(header, pcm...)
}
