// Package media wraps the ffmpeg/ffprobe CLIs. wago drives ffmpeg through
// pipes instead of linking libav: the Go library stays pure-stdlib (no cgo
// beyond the c-shared shim, no ffmpeg headers), works with any ffmpeg
// build, and inherits every codec the host ffmpeg ships (libx264, libopus,
// aac, flac, ...). Long-running decoders/encoders are managed by goroutines
// so the Node thread never blocks on pipe I/O.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	FfmpegBin  = "ffmpeg"
	FfprobeBin = "ffprobe"
)

var (
	probeOnce sync.Once
	probeOk   bool
	probeErr  error
)

// CheckFfmpeg verifies both binaries are usable; the result is cached.
func CheckFfmpeg() error {
	probeOnce.Do(func() {
		for _, bin := range []string{FfmpegBin, FfprobeBin} {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			out, err := exec.CommandContext(ctx, bin, "-version").CombinedOutput()
			cancel()
			if err != nil {
				probeErr = fmt.Errorf("%s not usable: %w (%s)", bin, err, strings.TrimSpace(string(out)))
				return
			}
		}
		probeOk = true
	})
	return probeErr
}

// Run executes ffmpeg once and waits, capturing stderr for diagnostics.
func Run(args []string, timeout time.Duration) error {
	if err := CheckFfmpeg(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, FfmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = nil
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg %s: %w: %s", strings.Join(args[:min(8, len(args))], " "), err, tail(&stderr, 2000))
	}
	return nil
}

func tail(b *bytes.Buffer, n int) string {
	s := strings.TrimSpace(b.String())
	if len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}

// ProbeInfo is the trimmed ffprobe result wago cares about.
type ProbeInfo struct {
	DurationSec float64 `json:"durationSec"`
	HasAudio    bool    `json:"hasAudio"`
	HasVideo    bool    `json:"hasVideo"`
	AudioRate   int     `json:"audioRate"`
	AudioCh     int     `json:"audioChannels"`
	VideoCodec  string  `json:"videoCodec"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	Fps         float64 `json:"fps"`
	Bitrate     int     `json:"bitrate"`
}

type probeStream struct {
	CodecType  string `json:"codec_type"`
	CodecName  string `json:"codec_name"`
	SampleRate string `json:"sample_rate"`
	Channels   int    `json:"channels"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	AvgFrameR  string `json:"avg_frame_rate"`
	RFrameR    string `json:"r_frame_rate"`
	Duration   string `json:"duration"`
}

type probeFormat struct {
	Duration string `json:"duration"`
	BitRate  string `json:"bit_rate"`
}

type probeDoc struct {
	Streams []probeStream `json:"streams"`
	Format  probeFormat   `json:"format"`
}

func parseRate(s string) int {
	var n int
	fmt.Sscanf(s, "%d", &n)
	return n
}

func parseSec(s string) float64 {
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err == nil {
		return f
	}
	return 0
}

func parseFps(s string) float64 {
	var num, den int
	if _, err := fmt.Sscanf(s, "%d/%d", &num, &den); err != nil || den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

// Probe runs ffprobe on a path and returns the trimmed info.
func Probe(path string) (*ProbeInfo, error) {
	if err := CheckFfmpeg(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, FfprobeBin,
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		path,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w: %s", path, err, tail(&out, 500))
	}
	var doc probeDoc
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", path, err)
	}
	info := &ProbeInfo{}
	info.DurationSec = parseSec(doc.Format.Duration)
	if info.DurationSec == 0 && len(doc.Streams) > 0 {
		info.DurationSec = parseSec(doc.Streams[0].Duration)
	}
	info.Bitrate = parseRate(doc.Format.BitRate)
	for _, st := range doc.Streams {
		switch st.CodecType {
		case "audio":
			info.HasAudio = true
			if info.AudioRate == 0 {
				info.AudioRate = parseRate(st.SampleRate)
				info.AudioCh = st.Channels
			}
		case "video":
			info.HasVideo = true
			if info.Width == 0 {
				info.Width, info.Height = st.Width, st.Height
				info.VideoCodec = st.CodecName
				info.Fps = parseFps(st.AvgFrameR)
				if info.Fps == 0 {
					info.Fps = parseFps(st.RFrameR)
				}
			}
		}
	}
	return info, nil
}

// StreamingProc is a long-running ffmpeg process with piped stdin/stdout.
// A goroutine pumps stdout into a byte channel with backpressure; stderr is
// collected continuously. Writers block (in Go) only when the pipe is
// full — never on the Node thread.
type StreamingProc struct {
	cmd      *exec.Cmd
	stdin    chan []byte
	stdout   chan []byte
	done     chan struct{}
	closeOne sync.Once
	errMu    sync.Mutex
	err      error
	closed   bool
}

// StartStreaming launches ffmpeg with the given args and piped stdio.
func StartStreaming(args []string) (*StreamingProc, error) {
	if err := CheckFfmpeg(); err != nil {
		return nil, err
	}
	cmd := exec.Command(FfmpegBin, args...)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	p := &StreamingProc{
		cmd:    cmd,
		stdin:  make(chan []byte, 256),
		stdout: make(chan []byte, 256),
		done:   make(chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// stdin pump: sends queued chunks; nil closes the pipe (EOF);
	// exits immediately when the process is killed via done.
	go func() {
		defer func() { _ = stdinPipe.Close() }()
		for {
			var chunk []byte
			select {
			case chunk = <-p.stdin:
			case <-p.done:
				return
			}
			if chunk == nil {
				return
			}
			if _, err := stdinPipe.Write(chunk); err != nil {
				p.setErr(fmt.Errorf("ffmpeg stdin: %w", err))
				return
			}
		}
	}()
	// stdout pump: 32 KiB reads into the channel.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := stdoutPipe.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case p.stdout <- chunk:
				case <-p.done:
					return
				}
			}
			if err != nil {
				close(p.stdout)
				return
			}
		}
	}()
	// reaper: records the exit error and releases Wait()ers exactly once.
	go func() {
		err := cmd.Wait()
		if err != nil {
			p.setErr(fmt.Errorf("ffmpeg %s: %w: %s", strings.Join(args[:min(8, len(args))], " "), err, tail(&stderr, 2000)))
		}
		p.finish()
	}()
	return p, nil
}

func (p *StreamingProc) setErr(err error) {
	p.errMu.Lock()
	if p.err == nil {
		p.err = err
	}
	p.errMu.Unlock()
}

// Err returns the process error (if any).
func (p *StreamingProc) Err() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return p.err
}

// finish closes the done channel exactly once (natural exit or Kill).
func (p *StreamingProc) finish() {
	p.closeOne.Do(func() { close(p.done) })
}

// Write queues data for ffmpeg's stdin (called from Go goroutines).
func (p *StreamingProc) Write(b []byte) {
	select {
	case p.stdin <- b:
	case <-p.done:
	}
}

// CloseStdin signals end of input.
func (p *StreamingProc) CloseStdin() {
	select {
	case p.stdin <- nil:
	case <-p.done:
	}
}

// Read pulls one available output chunk; ok=false means EOF (or stopped).
// Blocks until a chunk arrives — Go-side use only.
func (p *StreamingProc) Read() ([]byte, bool) {
	chunk, ok := <-p.stdout
	return chunk, ok
}

// TryRead states.
const (
	TryEmpty = 0 // nothing available yet
	TryData  = 1 // a chunk is available
	TryEOF   = 2 // the stream ended
)

// TryRead is the non-blocking variant used by the C API so the Node
// thread never waits on ffmpeg.
func (p *StreamingProc) TryRead() ([]byte, int) {
	select {
	case chunk, ok := <-p.stdout:
		if !ok {
			return nil, TryEOF
		}
		return chunk, TryData
	default:
		return nil, TryEmpty
	}
}

// Kill terminates the process and unblocks the pumps. Non-blocking.
func (p *StreamingProc) Kill() {
	p.errMu.Lock()
	if p.closed {
		p.errMu.Unlock()
		return
	}
	p.closed = true
	p.errMu.Unlock()
	p.finish()
	_ = p.cmd.Process.Kill()
}

// Wait blocks until ffmpeg exits. Call after CloseStdin.
func (p *StreamingProc) Wait() error {
	<-p.done
	return p.Err()
}

// Done exposes the termination channel.
func (p *StreamingProc) Done() <-chan struct{} { return p.done }

// IsExited reports whether the process ended (output may still be pending
// in the channel until drained by TryRead).
func (p *StreamingProc) IsExited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}
