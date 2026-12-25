package video

import (
	"encoding/json"
	"fmt"
	"sync"

	"wago/internal/media"
)

// LiveEncodeOptions configures a LiveEncoder session.
type LiveEncodeOptions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
	Fps    int `json:"fps"`
	// PixelFormat of the raw frames pushed from Node:
	// "bgr24" (default), "rgb24", "yuv420p", "gray".
	PixelFormat string `json:"pixel_format"`
	// Crf (default 18 for live; lower burns CPU) or Bitrate.
	Crf     int `json:"crf"`
	Bitrate int `json:"bitrate"`
	// Preset default "veryfast" — live encoding must keep up with the fps.
	Preset string `json:"preset"`
	// Profile default "high"; use "baseline" for maximum compatibility.
	Profile string `json:"profile"`
	// GopSeconds default 1 (frequent keyframes for low-latency relay).
	GopSeconds int `json:"gop_seconds"`
	// Tune e.g. "zerolatency" for live relay.
	Tune string `json:"tune"`
}

func normalizeLiveOptions(raw []byte) (LiveEncodeOptions, error) {
	var opts LiveEncodeOptions
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &opts); err != nil {
			return opts, err
		}
	}
	if opts.Width <= 0 || opts.Height <= 0 {
		return opts, fmt.Errorf("live encoder requires width and height")
	}
	if opts.Fps <= 0 {
		opts.Fps = 30
	}
	if opts.PixelFormat == "" {
		opts.PixelFormat = "bgr24"
	}
	if opts.Crf == 0 && opts.Bitrate == 0 {
		opts.Crf = 18
	}
	if opts.Preset == "" {
		opts.Preset = "veryfast"
	}
	if opts.Profile == "" {
		opts.Profile = "high"
	}
	if opts.GopSeconds <= 0 {
		opts.GopSeconds = 1
	}
	return opts, nil
}

// FrameBytes returns the expected raw frame size for the pixel format.
func FrameBytes(width, height int, pf string) int {
	switch pf {
	case "yuv420p":
		return width * height * 3 / 2
	case "gray":
		return width * height
	default:
		return width * height * 3
	}
}

// LiveEncoder is a persistent raw-video -> H.264 (Annex B) encoder over
// ffmpeg pipes. Push raw frames from Node, pull encoded chunks; a goroutine
// keeps the pipes draining so pushes never block the JS thread.
type LiveEncoder struct {
	mu      sync.Mutex
	proc    *media.StreamingProc
	opts    LiveEncodeOptions
	frame   []byte // exact frame accumulator
	frameSz int
	frames  int64
	bytes   int64
	err     error
}

// OpenLiveEncoder starts a raw-video encode session.
func OpenLiveEncoder(optsRaw []byte) (*LiveEncoder, error) {
	opts, err := normalizeLiveOptions(optsRaw)
	if err != nil {
		return nil, err
	}
	gop := opts.GopSeconds * opts.Fps
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "rawvideo",
		"-pixel_format", opts.PixelFormat,
		"-video_size", fmt.Sprintf("%dx%d", opts.Width, opts.Height),
		"-framerate", fmt.Sprintf("%d", opts.Fps),
		"-i", "pipe:0",
		"-c:v", "libx264",
		"-preset", opts.Preset,
		"-profile:v", opts.Profile,
		"-pix_fmt", "yuv420p",
		"-g", fmt.Sprintf("%d", gop),
		"-x264-params", "keyint=" + fmt.Sprintf("%d", gop),
	}
	if opts.Bitrate > 0 {
		args = append(args, "-b:v", fmt.Sprintf("%d", opts.Bitrate))
	} else {
		args = append(args, "-crf", fmt.Sprintf("%d", opts.Crf))
	}
	if opts.Tune != "" {
		args = append(args, "-tune", opts.Tune)
	}
	args = append(args, "-f", "h264", "pipe:1")
	proc, err := media.StartStreaming(args)
	if err != nil {
		return nil, err
	}
	return &LiveEncoder{
		proc:    proc,
		opts:    opts,
		frameSz: FrameBytes(opts.Width, opts.Height, opts.PixelFormat),
	}, nil
}

// PushFrame accepts raw frame bytes. Data may arrive in arbitrary chunk
// sizes; the session reassembles exact frames before writing to ffmpeg.
// Passing a nil chunk signals EOF.
func (l *LiveEncoder) PushFrame(chunk []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return l.err
	}
	if chunk == nil {
		l.proc.CloseStdin()
		return nil
	}
	l.frame = append(l.frame, chunk...)
	for len(l.frame) >= l.frameSz {
		f := make([]byte, l.frameSz)
		copy(f, l.frame[:l.frameSz])
		l.frame = l.frame[l.frameSz:]
		l.frames++
		l.proc.Write(f)
	}
	return nil
}

// Read states for ReadEncoded.
const (
	ReadEmpty = 0 // nothing ready yet
	ReadData  = 1 // a chunk is available
	ReadEOF   = 2 // the encoder stream ended
)

// ReadEncoded pulls an available H.264 Annex B chunk without ever
// blocking (the C API must not stall the Node thread).
func (l *LiveEncoder) ReadEncoded() ([]byte, int) {
	chunk, state := l.proc.TryRead()
	if state == media.TryData {
		l.mu.Lock()
		l.bytes += int64(len(chunk))
		l.mu.Unlock()
		return chunk, ReadData
	}
	if state == media.TryEOF {
		return nil, ReadEOF
	}
	return nil, ReadEmpty
}

// Err returns the session error, if any.
func (l *LiveEncoder) Err() error {
	if e := l.proc.Err(); e != nil {
		return e
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// FrameBytes is the expected raw frame size in bytes.
func (l *LiveEncoder) FrameBytes() int { return l.frameSz }

// Width of the raw frames.
func (l *LiveEncoder) Width() int { return l.opts.Width }

// Height of the raw frames.
func (l *LiveEncoder) Height() int { return l.opts.Height }

// PixelFormat of the raw frames pushed from Node.
func (l *LiveEncoder) PixelFormat() string { return l.opts.PixelFormat }

// IsEnded reports whether the encoder process exited; the output channel
// may still hold data, so keep reading until ReadEncoded returns ReadEOF.
func (l *LiveEncoder) IsEnded() bool {
	return l.proc.IsExited()
}

// Stats reports frames fed and bytes encoded so far.
func (l *LiveEncoder) Stats() (frames int64, bytes int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.frames, l.bytes
}

// Close kills the encoder process.
func (l *LiveEncoder) Close() {
	l.proc.Kill()
}

// Wait blocks until the encoder exits after EOF (Go-side use).
func (l *LiveEncoder) Wait() error {
	return l.proc.Wait()
}
