// Package video implements the wago video plane over the host ffmpeg:
// H.264 encoding at maximum practical quality (libx264 high profile, slow
// preset, low CRF), decoding to frames, probing and live encoding sessions
// for real-time pipelines.
package video

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"wago/internal/media"
)

// EncodeOptions is the JSON contract for wago_video_encode.
type EncodeOptions struct {
	// CRF: libx264 constant rate factor. 0 = lossless, 14–18 visually
	// lossless (default 14). Ignored when Bitrate is set.
	Crf int `json:"crf"`
	// Bitrate in bits/s (e.g. 8000000). When set, replaces CRF.
	Bitrate int `json:"bitrate"`
	// Preset: ultrafast..veryslow (default "slow").
	Preset string `json:"preset"`
	// Profile: baseline|main|high|high10|high422|high444 (default "high").
	Profile string `json:"profile"`
	// PixFmt: yuv420p (default, max compatibility), yuv422p, yuv444p10le...
	PixFmt string `json:"pix_fmt"`
	// Fps caps the output frame rate (0 = keep source).
	Fps int `json:"fps"`
	// Width/Height scale (0 keeps the axis; both 0 keeps the source size).
	Width  int `json:"width"`
	Height int `json:"height"`
	// GopSeconds between keyframes (default 2).
	GopSeconds int `json:"gop_seconds"`
	// Tune: film|animation|grain|stillimage|zerolatency... (default "")
	Tune string `json:"tune"`
	// AudioCodec: "copy" (default when audio exists), "aac", "none".
	AudioCodec string `json:"audio_codec"`
	// AudioBitrate for AAC re-encode (default 256000).
	AudioBitrate int `json:"audio_bitrate"`
	// Movflags "+faststart" by default for mp4 outputs.
	FastStart bool `json:"faststart"`
}

func normalizeEncodeOptions(raw []byte) EncodeOptions {
	var opts EncodeOptions
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &opts)
	}
	if opts.Crf == 0 && opts.Bitrate == 0 {
		opts.Crf = 14
	}
	if opts.Crf < 0 {
		opts.Crf = 0
	}
	if opts.Crf > 51 {
		opts.Crf = 51
	}
	if opts.Preset == "" {
		opts.Preset = "slow"
	}
	if opts.Profile == "" {
		opts.Profile = "high"
	}
	if opts.PixFmt == "" {
		opts.PixFmt = "yuv420p"
	}
	if opts.GopSeconds <= 0 {
		opts.GopSeconds = 2
	}
	if opts.AudioCodec == "" {
		opts.AudioCodec = "copy"
	}
	if opts.AudioBitrate <= 0 {
		opts.AudioBitrate = 256000
	}
	return opts
}

func scaleFilter(w, h int) string {
	if w <= 0 && h <= 0 {
		return ""
	}
	if w > 0 && h > 0 {
		return fmt.Sprintf("scale=%d:%d:flags=lanczos", w, h)
	}
	if w > 0 {
		return fmt.Sprintf("scale=%d:-2:flags=lanczos", w)
	}
	return fmt.Sprintf("scale=-2:%d:flags=lanczos", h)
}

// EncodeFile re-encodes a video at maximum practical quality.
func EncodeFile(in, out string, optsRaw []byte) error {
	opts := normalizeEncodeOptions(optsRaw)
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", in,
	}
	if f := scaleFilter(opts.Width, opts.Height); f != "" {
		args = append(args, "-vf", f)
	}
	if opts.Fps > 0 {
		args = append(args, "-r", fmt.Sprintf("%d", opts.Fps))
	}
	args = append(args, "-c:v", "libx264",
		"-preset", opts.Preset,
		"-profile:v", opts.Profile,
		"-pix_fmt", opts.PixFmt,
	)
	if opts.Bitrate > 0 {
		args = append(args, "-b:v", fmt.Sprintf("%d", opts.Bitrate), "-maxrate", fmt.Sprintf("%d", opts.Bitrate*2))
	} else {
		args = append(args, "-crf", fmt.Sprintf("%d", opts.Crf))
	}
	if opts.Tune != "" {
		args = append(args, "-tune", opts.Tune)
	}
	fps := 30.0
	if info, err := media.Probe(in); err == nil && info.Fps > 0 {
		fps = info.Fps
	}
	gop := int(float64(opts.GopSeconds) * fps)
	if gop > 0 {
		args = append(args, "-g", fmt.Sprintf("%d", gop), "-keyint_min", fmt.Sprintf("%d", gop))
	}
	switch opts.AudioCodec {
	case "none":
		args = append(args, "-an")
	case "copy":
		args = append(args, "-c:a", "copy")
	default: // aac etc.
		args = append(args, "-c:a", "aac", "-b:a", fmt.Sprintf("%d", opts.AudioBitrate))
	}
	if strings.HasSuffix(out, ".mp4") {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, out)
	return media.Run(args, 30*time.Minute)
}

// ExtractOptions controls wago_video_extract_frames.
type ExtractOptions struct {
	Format    string `json:"format"`  // "jpg" (default) | "png"
	Quality   int    `json:"quality"` // jpeg quality 2..31, lower is better (default 2)
	Fps       int    `json:"fps"`     // frames per second to extract (0 = every frame)
	MaxFrames int    `json:"max_frames"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// ExtractFrames dumps frames of a video as high-quality images into outDir.
// Returns the number of files written.
func ExtractFrames(in, outDir string, optsRaw []byte) (int, error) {
	var opts ExtractOptions
	if len(optsRaw) > 0 {
		_ = json.Unmarshal(optsRaw, &opts)
	}
	if opts.Format == "" {
		opts.Format = "jpg"
	}
	if opts.Quality <= 0 {
		opts.Quality = 2
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return 0, err
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", in}
	var filters []string
	if f := scaleFilter(opts.Width, opts.Height); f != "" {
		filters = append(filters, f)
	}
	if opts.Fps > 0 {
		filters = append(filters, fmt.Sprintf("fps=%d", opts.Fps))
	}
	if len(filters) > 0 {
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	codec := "mjpeg"
	pattern := "frame-%06d.jpg"
	if opts.Format == "png" {
		codec = "png"
		pattern = "frame-%06d.png"
	} else {
		args = append(args, "-q:v", fmt.Sprintf("%d", opts.Quality))
	}
	args = append(args, "-vsync", "vfr", "-c:v", codec, filepath.Join(outDir, pattern))
	if err := media.Run(args, 30*time.Minute); err != nil {
		return 0, err
	}
	// ffmpeg may fail after producing the requested frames with
	// max_frames; count what actually landed on disk.
	files, err := filepath.Glob(filepath.Join(outDir, "frame-*."+opts.Format))
	if err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, fmt.Errorf("no frames extracted from %s", in)
	}
	return len(files), nil
}

// frameRe matches the extractor's output names.
var frameRe = regexp.MustCompile(`frame-(\d+)\.(jpg|png)$`)

// FrameList returns sorted frame paths in outDir.
func FrameList(outDir, format string) []string {
	files, _ := filepath.Glob(filepath.Join(outDir, "frame-*."+format))
	sort.Slice(files, func(i, j int) bool {
		mi := frameRe.FindStringSubmatch(files[i])
		mj := frameRe.FindStringSubmatch(files[j])
		if mi == nil || mj == nil {
			return files[i] < files[j]
		}
		a, _ := strconv.Atoi(mi[1])
		b, _ := strconv.Atoi(mj[1])
		return a < b
	})
	return files
}
