package protocol

// These internal names cannot collide with valid function names.
const (
	VideoMetadataCall = "@video_metadata_call"
	VideoReadCall     = "@video_read_call"
)

func IsVideoCall(name string) bool { return name == VideoMetadataCall || name == VideoReadCall }

// VideoRequest is the durable decoder job. Only the harness can bind MediaType
// to a video reference actually present in the request.
type VideoRequest struct {
	VideoID    string       `json:"video_id"`
	MediaType  string       `json:"mediaType"`
	Start      *float64     `json:"start_seconds,omitempty"`
	End        float64      `json:"end_seconds,omitempty"`
	Modalities []string     `json:"modalities,omitempty"`
	Frames     *VideoFrames `json:"frames,omitempty"`
}

type VideoFrames struct {
	FPS  float64                            `json:"fps"`
	Crop *struct{ X, Y, Width, Height int } `json:"crop,omitempty"`
	Size *struct{ Width, Height int }       `json:"size,omitempty"`
}

type VideoMetadata struct {
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	FPS      float64 `json:"source_fps"`
	Duration float64 `json:"duration_seconds"`
	HasAudio bool    `json:"has_audio"`
}

// Only digest and source time go into the conversation. Data is transient.
type VideoSample struct {
	Seconds float64 `json:"seconds"`
	Blob    string  `json:"blob"`
	Data    []byte  `json:"-"`
}

type VideoResult struct {
	Metadata   *VideoMetadata `json:"metadata,omitempty"`
	Frames     []VideoSample  `json:"frames,omitempty"`
	Audio      *VideoSample   `json:"audio,omitempty"`
	Diagnostic string         `json:"diagnostic,omitempty"`
}
