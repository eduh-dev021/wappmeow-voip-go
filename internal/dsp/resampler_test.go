package dsp

import (
	"math"
	"testing"
)

// generateSine produces n samples of a sine at freq/rate with amplitude a.
func generateSine(freq float64, rate int, n int, amp float64) []float32 {
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = float32(amp * math.Sin(2*math.Pi*freq*float64(i)/float64(rate)))
	}
	return out
}

// snrDb compares a signal against a reference (both float32, same length)
// and returns 20*log10(refPower/errorPower) in dB.
func snrDb(got, ref []float32) float64 {
	if len(got) != len(ref) {
		panic("length mismatch")
	}
	var sig, err float64
	for i := range ref {
		sig += float64(ref[i]) * float64(ref[i])
		d := float64(got[i]) - float64(ref[i])
		err += d * d
	}
	if err == 0 {
		return 200
	}
	return 10 * math.Log10(sig/err)
}

// TestResamplerSNR checks that resampling a 1 kHz sine 48k->16k at every
// quality level keeps the signal clean (the whole point of the engine).
func TestResamplerSNR(t *testing.T) {
	const rateIn, rateOut = 48000, 16000
	n := 3 * rateIn // 3 s
	in := generateSine(1000, rateIn, n, 0.5)
	ref := generateSine(1000, rateOut, n*rateOut/rateIn, 0.5)
	for _, q := range []int{QualityFast, QualityHQ, QualityMax} {
		out := ResampleBuffer(in, rateIn, rateOut, q)
		if len(out) < len(ref)-2 || len(out) > len(ref)+2 {
			t.Fatalf("quality %d: length %d, expected ~%d", q, len(out), len(ref))
		}
		m := len(ref)
		if len(out) < m {
			m = len(out)
		}
		snr := snrDb(out[:m], ref[:m])
		t.Logf("quality %d: SNR %.1f dB over %d samples", q, snr, m)
		if snr < 50 {
			t.Errorf("quality %d: SNR %.1f dB < 50 dB", q, snr)
		}
	}
}

// TestResamplerAntiAlias checks that tones above the 8 kHz output Nyquist
// are strongly attenuated when going 48k -> 16k. Measured on the steady
// state (edges excluded: the input start is a step and rings like any
// real filter would).
func TestResamplerAntiAlias(t *testing.T) {
	const rateIn, rateOut = 48000, 16000
	n := 2 * rateIn
	for _, q := range []int{QualityHQ, QualityMax} {
		for _, freq := range []float64{10000, 12000} {
			in := generateSine(freq, rateIn, n, 0.5)
			out := ResampleBuffer(in, rateIn, rateOut, q)
			var sum float64
			lo, hi := 2000, len(out)-2000
			for _, v := range out[lo:hi] {
				sum += float64(v) * float64(v)
			}
			rms := math.Sqrt(sum / float64(hi-lo))
			attenDb := 20 * math.Log10(0.5/(rms*math.Sqrt2+1e-12))
			t.Logf("q%d %.0f kHz alias: steady-state rms %.6f -> attenuation %.1f dB", q, freq/1000, rms, attenDb)
			if attenDb < 45 {
				t.Errorf("q%d %.0f kHz: attenuation %.1f dB < 45 dB", q, freq/1000, attenDb)
			}
		}
	}
}

// TestResamplerPassbandFlatness resamples white noise 16k -> 48k and
// verifies energy is preserved (no big passband droop).
func TestResamplerPassbandEnergy(t *testing.T) {
	const rateIn, rateOut = 16000, 48000
	n := rateIn // 1 s
	in := make([]float32, n)
	var rmsIn float64
	for i := range in {
		// deterministic pseudo-noise
		in[i] = float32(math.Sin(float64(i)*12.9898) * 43758.5453)
		in[i] = in[i] - float32(math.Trunc(float64(in[i]))) // [-1,1)
		rmsIn += float64(in[i]) * float64(in[i])
	}
	rmsIn = math.Sqrt(rmsIn / float64(n))
	out := ResampleBuffer(in, rateIn, rateOut, QualityHQ)
	var rmsOut float64
	for _, v := range out {
		rmsOut += float64(v) * float64(v)
	}
	rmsOut = math.Sqrt(rmsOut / float64(len(out)))
	ratio := rmsOut / rmsIn
	t.Logf("in RMS %.4f -> out RMS %.4f (ratio %.3f, len %d)", rmsIn, rmsOut, ratio, len(out))
	if ratio < 0.8 || ratio > 1.2 {
		t.Errorf("passband energy ratio %.3f outside 0.8..1.2", ratio)
	}
}

// TestResamplerStreamingChunks feeds the resampler in awkward chunk sizes
// and must match the one-shot result exactly.
func TestResamplerStreamingChunks(t *testing.T) {
	in := generateSine(440, 48000, 48000, 0.5)
	oneShot := ResampleBuffer(in, 48000, 16000, QualityHQ)

	r := NewResampler(48000, 16000, QualityHQ)
	var streaming []float32
	tmp := make([]float32, 333) // deliberately not frame-aligned
	for off := 0; off < len(in); off += 700 {
		end := off + 700
		if end > len(in) {
			end = len(in)
		}
		r.Write(in[off:end])
		for {
			n := r.Read(tmp)
			if n == 0 {
				break
			}
			streaming = append(streaming, tmp[:n]...)
		}
	}
	streaming = append(streaming, r.Flush()...)

	if len(streaming) != len(oneShot) {
		t.Fatalf("streaming len %d != one-shot len %d", len(streaming), len(oneShot))
	}
	maxDiff := 0.0
	for i := range oneShot {
		if d := math.Abs(float64(streaming[i] - oneShot[i])); d > maxDiff {
			maxDiff = d
		}
	}
	t.Logf("streaming vs one-shot max diff: %g over %d samples", maxDiff, len(oneShot))
	if maxDiff > 1e-6 {
		t.Errorf("streaming differs from one-shot by %g", maxDiff)
	}
}

// TestAGC lifts a quiet signal to the target without exceeding the ceiling.
func TestAGC(t *testing.T) {
	agc := NewAGC(0.1, 12, 10, 250, 16000, true)
	quiet := generateSine(1000, 16000, 16000, 0.05) // -26 dBFS
	buf := make([]float32, len(quiet))
	copy(buf, quiet)
	for i := 0; i < 4; i++ { // several chunks let the gain settle
		agc.Process(buf[i*4000 : (i+1)*4000])
	}
	var peak, sum float64
	for _, v := range buf {
		if a := math.Abs(float64(v)); a > peak {
			peak = a
		}
		sum += float64(v) * float64(v)
	}
	rms := math.Sqrt(sum / float64(len(buf)))
	t.Logf("AGC: rms %.4f (target 0.1), peak %.4f", rms, peak)
	if rms < 0.04 {
		t.Errorf("AGC failed to lift: rms %.4f", rms)
	}
	if peak > 1.0 {
		t.Errorf("AGC clipped above full scale: peak %.4f", peak)
	}
}

// TestDownmix checks equal-power mono fold of a stereo identidade signal.
func TestDownmix(t *testing.T) {
	mono := generateSine(1000, 48000, 100, 0.5)
	stereo := UpmixMono(mono)
	back := DownmixStereo(stereo)
	maxDiff := 0.0
	for i := range mono {
		if d := math.Abs(float64(mono[i] - back[i])); d > maxDiff {
			maxDiff = d
		}
	}
	if maxDiff > 1e-6 {
		t.Errorf("downmix round-trip diff %g", maxDiff)
	}
}

// TestMeter sanity of dBFS math.
func TestMeter(t *testing.T) {
	amp := 0.5 // -6.02 dBFS peak, RMS of sine = peak/sqrt(2)
	buf := generateSine(1000, 16000, 1600, amp)
	m := Meter(buf, 1, 0)
	if math.Abs(m.PeakDb-(-6.0206)) > 0.01 {
		t.Errorf("peak %.3f dBFS != -6.021", m.PeakDb)
	}
	if math.Abs(m.RmsDb-(-9.0314)) > 0.05 {
		t.Errorf("rms %.3f dBFS != -9.031", m.RmsDb)
	}
	if m.Silent {
		t.Error("sine should not be silent")
	}
	silence := Meter(make([]float32, 100), 1, 0)
	if !silence.Silent {
		t.Error("zeros should be silent")
	}
}

// BenchmarkResample48kTo16k measures the wire-path cost per second of audio.
func BenchmarkResample48kTo16k(b *testing.B) {
	in := generateSine(1000, 48000, 48000, 0.5) // 1 s per iteration
	for i := 0; i < b.N; i++ {
		out := ResampleBuffer(in, 48000, 16000, QualityMax)
		_ = out
	}
}
