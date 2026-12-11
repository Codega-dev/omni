package parakeet

import "math"

// fftPlan holds the twiddle factors and bit-reversal permutation for one
// transform size, so a recording's thousands of frames pay for them once.
//
// **invariant:** size is a power of two, and len(cos)==len(sin)==size/2.
type fftPlan struct {
	size int
	cos  []float64
	sin  []float64
	rev  []int
}

// newFFTPlan prepares an in-place radix-2 transform of the given size, which
// must be a power of two.
func newFFTPlan(size int) *fftPlan {
	p := &fftPlan{
		size: size,
		cos:  make([]float64, size/2),
		sin:  make([]float64, size/2),
		rev:  make([]int, size),
	}
	for i := range p.cos {
		angle := -2 * math.Pi * float64(i) / float64(size)
		p.cos[i], p.sin[i] = math.Cos(angle), math.Sin(angle)
	}
	bits := 0
	for 1<<bits < size {
		bits++
	}
	for i := range p.rev {
		r := 0
		for b := 0; b < bits; b++ {
			if i&(1<<b) != 0 {
				r |= 1 << (bits - 1 - b)
			}
		}
		p.rev[i] = r
	}
	return p
}

// powerSpectrum transforms one real frame (length plan.size) and returns the
// squared magnitude of bins 0..size/2 — the power spectrum the mel filterbank
// integrates. re and im are scratch buffers of length size, reused across
// frames so a long recording does not allocate per frame.
func (p *fftPlan) powerSpectrum(frame, re, im, out []float64) {
	for i, r := range p.rev {
		re[i] = frame[r]
		im[i] = 0
	}
	for length := 2; length <= p.size; length <<= 1 {
		step := p.size / length
		half := length / 2
		for start := 0; start < p.size; start += length {
			for k := 0; k < half; k++ {
				c, s := p.cos[k*step], p.sin[k*step]
				i, j := start+k, start+k+half
				tr := re[j]*c - im[j]*s
				ti := re[j]*s + im[j]*c
				re[j], im[j] = re[i]-tr, im[i]-ti
				re[i], im[i] = re[i]+tr, im[i]+ti
			}
		}
	}
	for i := range out {
		out[i] = re[i]*re[i] + im[i]*im[i]
	}
}
