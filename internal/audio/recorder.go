package audio

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sync"

	"wago/internal/dsp"
)

// Recorder writes a float32 WAV file with independent upsampled channels —
// the stereo call recorder (left = inbound peer, right = outbound self) or
// a mono recorder, at up to 48 kHz studio rate.
type Recorder struct {
	mu       sync.Mutex
	file     *os.File
	rate     int
	channels int
	written  uint64 // data bytes written
	ups      []*dsp.Resampler
	bufs     [][]float32 // per-channel staging for frame alignment
}

// OpenRecorder creates outPath with rate/channels (48 kHz stereo default).
func OpenRecorder(outPath string, rate, channels int) (*Recorder, error) {
	if rate <= 0 {
		rate = 48000
	}
	if channels <= 0 {
		channels = 2
	}
	f, err := os.Create(outPath)
	if err != nil {
		return nil, err
	}
	r := &Recorder{
		file:     f,
		rate:     rate,
		channels: channels,
		bufs:     make([][]float32, channels),
	}
	// placeholder RIFF header, finalized on Close
	if err := r.writeHeader(0); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

// PushChunk appends mono source samples to channel ch, upsampling from
// srcRate to the recorder rate with the windowed-sinc engine.
func (r *Recorder) PushChunk(ch int, samples []float32, srcRate int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return fmt.Errorf("recorder closed")
	}
	if ch < 0 || ch >= r.channels {
		return fmt.Errorf("channel %d out of range (0..%d)", ch, r.channels-1)
	}
	if len(samples) == 0 {
		return nil
	}
	for len(r.ups) < r.channels {
		r.ups = append(r.ups, dsp.NewResampler(srcRate, r.rate, dsp.QualityHQ))
	}
	up := r.ups[ch]
	if srcRate != r.rate {
		up.Write(samples)
		out := make([]float32, 4096)
		for {
			n := up.Read(out)
			if n == 0 {
				break
			}
			r.bufs[ch] = append(r.bufs[ch], out[:n]...)
		}
	} else {
		r.bufs[ch] = append(r.bufs[ch], samples...)
	}
	return r.flushAligned()
}

// flushAligned writes complete frames across all channels.
func (r *Recorder) flushAligned() error {
	n := len(r.bufs[0])
	for i := 1; i < len(r.bufs); i++ {
		if len(r.bufs[i]) < n {
			n = len(r.bufs[i])
		}
	}
	if n == 0 {
		return nil
	}
	frame := make([]float32, 0, n*r.channels)
	for i := 0; i < n; i++ {
		for c := range r.bufs {
			frame = append(frame, r.bufs[c][i])
		}
	}
	for c := range r.bufs {
		copy(r.bufs[c], r.bufs[c][n:])
		r.bufs[c] = r.bufs[c][:len(r.bufs[c])-n]
	}
	buf := make([]byte, len(frame)*4)
	for i, v := range frame {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	w, err := r.file.Write(buf)
	if err != nil {
		return err
	}
	r.written += uint64(w)
	return nil
}

// writeHeader rewrites the 44-byte RIFF/WAVE header (IEEE float, 32-bit).
func (r *Recorder) writeHeader(dataLen uint32) error {
	buf := make([]byte, 44)
	copy(buf[0:], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:], 36+dataLen)
	copy(buf[8:], "WAVE")
	copy(buf[12:], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:], 16)
	binary.LittleEndian.PutUint16(buf[20:], 3) // WAVE_FORMAT_IEEE_FLOAT
	binary.LittleEndian.PutUint16(buf[22:], uint16(r.channels))
	binary.LittleEndian.PutUint32(buf[24:], uint32(r.rate))
	binary.LittleEndian.PutUint32(buf[28:], uint32(r.rate*r.channels*4))
	binary.LittleEndian.PutUint16(buf[32:], uint16(r.channels*4))
	binary.LittleEndian.PutUint16(buf[34:], 32)
	copy(buf[36:], "data")
	binary.LittleEndian.PutUint32(buf[40:], dataLen)
	_, err := r.file.WriteAt(buf, 0)
	return err
}

// Close finalizes the RIFF header and closes the file.
func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := r.writeHeader(uint32(r.written))
	if cerr := r.file.Close(); err == nil {
		err = cerr
	}
	r.file = nil
	return err
}
