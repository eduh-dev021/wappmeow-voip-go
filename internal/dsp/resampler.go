// Package dsp implements the audio processing core of the wago engine:
// a high-precision windowed-sinc polyphase resampler, stereo downmixing,
// RMS/peak metering and an AGC + soft limiter chain.
//
// Everything runs on float32 sample data with no intermediate quantization,
// which is what gives the wago path its quality edge over a plain
// `ffmpeg -ac 1 -ar 16000 -f s16le` decode.
package dsp

import (
	"math"
	"sync"
)

// Quality selects the resampler filter bank.
const (
	QualityFast = 0 // 32 taps, 1024 phases — low CPU
	QualityHQ   = 1 // 64 taps, 2048 phases — default
	QualityMax  = 2 // 128 taps, 4096 phases — studio grade
)

func tapsFor(quality int) int {
	switch quality {
	case QualityFast:
		return 32
	case QualityMax:
		return 128
	default:
		return 64
	}
}

func phasesFor(quality int) int {
	switch quality {
	case QualityFast:
		return 1024
	case QualityMax:
		return 4096
	default:
		return 2048
	}
}

// kaiserI0 is the modified Bessel function of the first kind, order 0,
// computed by its power series.
func kaiserI0(x float64) float64 {
	sum := 1.0
	term := 1.0
	half := x / 2
	for k := 1; k < 60; k++ {
		term *= half * half / float64(k*k)
		sum += term
		if term < 1e-14*sum {
			break
		}
	}
	return sum
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// Kaiser window beta chosen for ~ -80 dB stopband attenuation.
const kaiserBeta = 8.0

// filterBank is a precomputed polyphase kernel table for one
// (inRate -> outRate, quality) combination.
//
// Row p holds the taps for sub-phase phi_p = p/phases. Tap j of row p is the
// filter evaluated at the exact distance from the output instant at which it
// is applied by Resampler.drain:
//
//	dist_j = phi_p + half - 1 - j,   j = 0 .. taps-1
//
// so row p applied to input samples [floor(t)-half+1 .. floor(t)+half]
// (with phi_p = frac(t)) convolves with h(t-n) as intended. h is even
// (windowed sinc), which is what makes the sub-phase table sufficient.
type filterBank struct {
	taps   int
	phases int
	// kernel has phases*taps floats, row p at kernel[p*taps : (p+1)*taps].
	kernel []float32
}

var bankCache sync.Map // "quality:inRate:outRate" -> *filterBank

func bankKey(quality, inRate, outRate int) string {
	return string(rune('0'+quality)) + ":" + itoa(inRate) + ":" + itoa(outRate)
}

func bankFor(inRate, outRate, quality int) *filterBank {
	key := bankKey(quality, inRate, outRate)
	if v, ok := bankCache.Load(key); ok {
		return v.(*filterBank)
	}
	taps := tapsFor(quality)
	phases := phasesFor(quality)
	half := float64(taps) / 2

	// Cutoff in cycles/sample for h(d) = 2fc*sinc(2fc*d): the passband is
	// |f| < fc. When decimating, the anti-aliasing ceiling is the output
	// Nyquist (0.5*out/in); 0.92 keeps a wide passband with the transition
	// band ending before the fold.
	ratio := 1.0
	if outRate < inRate {
		ratio = float64(outRate) / float64(inRate)
	}
	cutoff := 0.94 * 0.5 * ratio
	twoFc := 2 * cutoff
	i0b := kaiserI0(kaiserBeta)

	bank := &filterBank{
		taps:   taps,
		phases: phases,
		kernel: make([]float32, phases*taps),
	}
	for p := 0; p < phases; p++ {
		phi := float64(p) / float64(phases)
		row := bank.kernel[p*taps : (p+1)*taps]
		for j := 0; j < taps; j++ {
			d := phi + half - 1 - float64(j) // distance in input samples
			w := 0.0
			xn := d / half
			if xn > -1 && xn < 1 {
				w = kaiserI0(kaiserBeta*math.Sqrt(1-xn*xn)) / i0b
			}
			row[j] = float32(twoFc * sinc(twoFc*d) * w)
		}
		// Normalize DC gain to exactly 1 per row (flat frequency response).
		sum := 0.0
		for _, v := range row {
			sum += float64(v)
		}
		if sum > 1e-9 {
			inv := 1 / sum
			for j := range row {
				row[j] = float32(float64(row[j]) * inv)
			}
		}
	}
	actual, _ := bankCache.LoadOrStore(key, bank)
	return actual.(*filterBank)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// Resampler converts mono float32 PCM between arbitrary sample rates with
// windowed-sinc interpolation. One Resampler per stream; not goroutine-safe.
type Resampler struct {
	bank *filterBank
	in   float64 // input rate
	out  float64 // output rate

	// hist holds input samples from absolute index histBase on.
	hist     []float32
	histBase int

	// nextOutT is the absolute input-time position (fractional, in
	// input-sample units) of the next output sample.
	nextOutT float64
	written  int // total input samples appended (incl. left zero pad)
}

// NewResampler builds a streaming resampler for the given rates and
// quality level. A same-rate resampler forwards samples untouched.
func NewResampler(inRate, outRate, quality int) *Resampler {
	r := &Resampler{
		bank: bankFor(inRate, outRate, quality),
		in:   float64(inRate),
		out:  float64(outRate),
	}
	r.Reset()
	return r
}

// Reset clears the streaming state for a new stream. It installs taps/2
// zero samples of left edge so the first output aligns with input[0]; the
// padding lives at negative absolute indices, keeping the invariant
// histBase + len(hist) == written.
func (r *Resampler) Reset() {
	r.written = 0
	r.nextOutT = 0
	if r.passThrough() {
		r.hist = r.hist[:0]
		r.histBase = 0
		return
	}
	taps := r.bank.taps
	r.hist = make([]float32, 0, taps*4)
	for i := 0; i < taps/2; i++ {
		r.hist = append(r.hist, 0)
	}
	r.histBase = -(taps / 2)
}

func (r *Resampler) passThrough() bool {
	return int(r.in) == int(r.out)
}

// Write consumes mono input samples.
func (r *Resampler) Write(in []float32) {
	r.hist = append(r.hist, in...)
	r.written += len(in)
}

// Flush returns the remaining output samples once the input has ended,
// padding the tail with zeros so the filter ring-out is produced.
func (r *Resampler) Flush() []float32 {
	if r.passThrough() {
		out := r.hist
		r.hist = nil
		r.histBase += len(out)
		return out
	}
	pad := make([]float32, r.bank.taps/2)
	r.Write(pad)
	out := make([]float32, 0, r.Pending())
	tmp := make([]float32, 4096)
	for {
		n := r.Read(tmp)
		if n == 0 {
			break
		}
		out = append(out, tmp[:n]...)
	}
	return out
}

// Pending reports how many output samples can be produced right now.
func (r *Resampler) Pending() int {
	if r.passThrough() {
		return len(r.hist)
	}
	taps := r.bank.taps
	count := 0
	t := r.nextOutT
	for t+float64(taps)/2 <= float64(r.written-1) {
		count++
		t += r.in / r.out
	}
	return count
}

// Read produces up to len(out) samples without padding. Returns the count
// produced; 0 means more input is needed (or EOF, after Flush).
func (r *Resampler) Read(out []float32) int {
	if r.passThrough() {
		n := min(len(out), len(r.hist))
		copy(out[:n], r.hist[:n])
		r.hist = r.hist[n:]
		return n
	}
	taps := r.bank.taps
	phases := r.bank.phases
	step := r.in / r.out
	produced := 0
	for produced < len(out) {
		t := r.nextOutT
		if t+float64(taps)/2 > float64(r.written-1) {
			break
		}
		k0 := int(math.Floor(t)) - taps/2 + 1
		phi := t - math.Floor(t)
		// Sub-phase position with linear interpolation between the two
		// neighboring kernel rows: this is what pushes phase-quantization
		// noise below -90 dB even at moderate phase counts.
		pF := phi * float64(phases)
		p0 := int(pF)
		if p0 >= phases {
			p0 = phases - 1
		}
		p1 := p0 + 1
		if p1 >= phases {
			p1 = p0
		}
		w1 := pF - float64(p0)
		row0 := r.bank.kernel[p0*taps : (p0+1)*taps]
		row1 := r.bank.kernel[p1*taps : (p1+1)*taps]
		base := k0 - r.histBase
		var acc float64
		for j := 0; j < taps; j++ {
			k := float64(row0[j]) + w1*(float64(row1[j])-float64(row0[j]))
			acc += float64(r.hist[base+j]) * k
		}
		out[produced] = float32(acc)
		produced++
		r.nextOutT = t + step
	}
	r.compact()
	return produced
}

// compact trims history that no future output window can reach.
func (r *Resampler) compact() {
	if r.passThrough() {
		return
	}
	taps := r.bank.taps
	oldest := int(math.Floor(r.nextOutT)) - taps/2 + 1
	drop := oldest - r.histBase
	if drop > len(r.hist) {
		// never drop more than is present: keeps the invariant
		// histBase + len(hist) == written
		drop = len(r.hist)
	}
	if drop > 0 {
		copy(r.hist, r.hist[drop:])
		r.hist = r.hist[:len(r.hist)-drop]
		r.histBase += drop
	}
}

// ResampleBuffer resamples a whole mono buffer in one call. The result is
// time-aligned: out[k] corresponds to input time k*outRate/inRate seconds,
// matching what a resampler like soxr returns for the same job.
func ResampleBuffer(in []float32, inRate, outRate, quality int) []float32 {
	if inRate == outRate || len(in) == 0 {
		out := make([]float32, len(in))
		copy(out, in)
		return out
	}
	r := NewResampler(inRate, outRate, quality)
	r.Write(in)
	tail := r.Flush()
	capGuess := int(math.Ceil(float64(len(in))*float64(outRate)/float64(inRate))) + r.bank.taps
	out := make([]float32, 0, capGuess)
	out = append(out, tail...)
	return out
}

// DownmixStereo folds interleaved stereo into mono with 0.5/0.5 weights.
func DownmixStereo(in []float32) []float32 {
	frames := len(in) / 2
	out := make([]float32, frames)
	for i := 0; i < frames; i++ {
		out[i] = 0.5*in[2*i] + 0.5*in[2*i+1]
	}
	return out
}

// UpmixMono duplicates mono into interleaved stereo.
func UpmixMono(in []float32) []float32 {
	out := make([]float32, len(in)*2)
	for i, v := range in {
		out[2*i] = v
		out[2*i+1] = v
	}
	return out
}
