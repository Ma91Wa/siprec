package media

import (
	"encoding/binary"
	"fmt"

	"github.com/hraban/opus"
)

var (
	muLawDecodeTable [256]int16
	aLawDecodeTable  [256]int16
)

func init() {
	for i := 0; i < 256; i++ {
		muLawDecodeTable[i] = decodeMuLawSample(byte(i))
		aLawDecodeTable[i] = decodeALawSample(byte(i))
	}
}

// DecodeAudioPayload converts codec-specific RTP payload bytes into 16-bit PCM.
// The returned slice uses little-endian byte ordering.
func DecodeAudioPayload(payload []byte, codecName string) ([]byte, error) {
	switch codecName {
	case "", "PCMU", "G711U", "G.711U", "G711MU":
		return muLawToPCM(payload), nil
	case "PCMA", "G711A", "G.711A":
		return aLawToPCM(payload), nil
	case "L16", "LINEAR16":
		// Already 16-bit linear PCM
		return append([]byte(nil), payload...), nil
	case "OPUS":
		// Opus stereo at 48kHz
		codecInfo := CodecInfo{Name: "OPUS", SampleRate: 48000, Channels: 2}
		return decodeOpusPacket(payload, codecInfo)
	case "OPUS_MONO":
		// Opus mono at 48kHz
		codecInfo := CodecInfo{Name: "OPUS_MONO", SampleRate: 48000, Channels: 1}
		return decodeOpusPacket(payload, codecInfo)
	case "G722":
		// G.722 wideband - decode using SB-ADPCM decoder
		return decodeG722Packet(payload)
	case "EVS", "EVS_WB", "EVS_SWB":
		// Enhanced Voice Services
		var codecInfo CodecInfo
		switch codecName {
		case "EVS":
			codecInfo = CodecInfo{Name: "EVS", SampleRate: 16000, Channels: 1}
		case "EVS_WB":
			codecInfo = CodecInfo{Name: "EVS_WB", SampleRate: 32000, Channels: 1}
		case "EVS_SWB":
			codecInfo = CodecInfo{Name: "EVS_SWB", SampleRate: 48000, Channels: 1}
		}
		return processEVSPacket(payload, codecInfo)
	case "G729", "G.729", "G729A":
		// G.729 CS-ACELP (and Annex A which is decoder-compatible)
		return decodeG729Packet(payload)
	default:
		return nil, fmt.Errorf("unsupported codec for PCM conversion: %s", codecName)
	}
}

func muLawToPCM(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}

	out := make([]byte, len(payload)*2)
	for i, b := range payload {
		sample := muLawDecodeTable[b]
		out[2*i] = byte(sample)
		out[2*i+1] = byte(sample >> 8)
	}
	return out
}

func aLawToPCM(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}

	out := make([]byte, len(payload)*2)
	for i, b := range payload {
		sample := aLawDecodeTable[b]
		out[2*i] = byte(sample)
		out[2*i+1] = byte(sample >> 8)
	}
	return out
}

func decodeMuLawSample(uval byte) int16 {
	uval = ^uval
	sign := int16(uval & 0x80)
	exponent := (uval >> 4) & 0x07
	mantissa := uval & 0x0F
	magnitude := ((int16(mantissa) << 3) + 0x84) << exponent
	magnitude -= 0x84
	if sign != 0 {
		return -magnitude
	}
	return magnitude
}

func decodeALawSample(aval byte) int16 {
	aval ^= 0x55
	sign := int16(aval & 0x80)
	exponent := (aval >> 4) & 0x07
	mantissa := aval & 0x0F

	var magnitude int16
	switch exponent {
	case 0:
		magnitude = int16(mantissa<<4) + 8
	case 1:
		magnitude = int16(mantissa<<5) + 0x108
	default:
		magnitude = (int16(mantissa<<5) + 0x108) << (exponent - 1)
	}

	if sign != 0 {
		return -magnitude
	}
	return magnitude
}

// =============================================================================
// G.722 Decoder - ITU-T G.722 Sub-band ADPCM at 64 kbit/s
// =============================================================================

// G722Decoder implements the ITU-T G.722 decoder
type G722Decoder struct {
	// Lower sub-band state
	lowBand g722BandState
	// Higher sub-band state
	highBand g722BandState
	// QMF filter states
	qmfSignalHistory [24]int
}

type g722BandState struct {
	s   int // Reconstructed signal
	sp  int // Predicted signal
	r   [3]int
	a   [3]int // Predictor coefficients (pole section)
	p   [3]int // Partial signal
	d   [7]int // Quantized difference signal
	b   [7]int // Predictor coefficients (zero section)
	sg  [7]int // Sign of difference signal
	nb  int    // Delay line for scale factor
	det int    // Scale factor (step size)
}

// G.722 quantization tables per ITU-T G.722
var (
	// Scale factor adaptation table (Table 9/G.722)
	g722LowerILB = []int{
		2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383,
		2435, 2489, 2543, 2599, 2656, 2714, 2774, 2834,
		2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371,
		3444, 3520, 3597, 3676, 3756, 3838, 3922, 4008,
	}

	// Lower sub-band quantizer adaptation speed control (Table 10/G.722)
	g722LowerWL = []int{
		-60, -30, 58, 172, 334, 538, 1198, 3042,
	}

	// Lower sub-band inverse quantizer outputs - 64 entries for 6-bit codes (Table 12/G.722)
	g722LowerRQ = []int{
		-2048, -1792, -1536, -1280, -1024, -768, -512, -256,
		0, 256, 512, 768, 1024, 1280, 1536, 1792,
		-1984, -1856, -1728, -1600, -1472, -1344, -1216, -1088,
		-960, -832, -704, -576, -448, -320, -192, -64,
		64, 192, 320, 448, 576, 704, 832, 960,
		1088, 1216, 1344, 1472, 1600, 1728, 1856, 1984,
		-1920, -1664, -1408, -1152, -896, -640, -384, -128,
		128, 384, 640, 896, 1152, 1408, 1664, 1920,
	}

	// Higher sub-band inverse quantizer outputs (Table 7/G.722)
	g722HigherIH = []int{-816, -280, 280, 816}

	// Higher sub-band inverse quantizer multiplier (Table 8/G.722)
	g722HigherWH = []int{0, -214, 798, 0}

	// QMF filter coefficients (Table 6/G.722)
	g722QMFCoeffs = []int{
		3, -11, 12, 32, -210, 951, 3876, -805,
		362, -156, 53, -11,
	}
)

// NewG722Decoder creates a new G.722 decoder
func NewG722Decoder() *G722Decoder {
	d := &G722Decoder{}
	d.reset()
	return d
}

func (d *G722Decoder) reset() {
	d.lowBand.det = 32
	d.highBand.det = 8
}

// decodeG722Packet decodes a G.722 payload to 16-bit PCM at 16kHz
func decodeG722Packet(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("empty G.722 payload")
	}

	decoder := NewG722Decoder()

	// G.722 encodes 8kHz signal at 64kbit/s, producing 16kHz output
	// Each byte produces 2 output samples
	pcmData := make([]byte, len(payload)*4) // 2 samples * 2 bytes per sample

	for i, codeByte := range payload {
		// Extract the lower (6 bits) and higher (2 bits) sub-band codes
		ilow := int(codeByte) & 0x3F
		ihigh := (int(codeByte) >> 6) & 0x03

		// Decode lower sub-band
		rlow := decoder.decodeLowerSubBand(ilow)

		// Decode higher sub-band
		rhigh := decoder.decodeHigherSubBand(ihigh)

		// QMF synthesis filter to produce two output samples
		xout1, xout2 := decoder.qmfSynthesis(rlow, rhigh)

		// Write samples in little-endian format
		idx := i * 4
		binary.LittleEndian.PutUint16(pcmData[idx:], uint16(clampInt16(xout1)))
		binary.LittleEndian.PutUint16(pcmData[idx+2:], uint16(clampInt16(xout2)))
	}

	return pcmData, nil
}

// decodeLowerSubBand decodes the lower sub-band ADPCM
func (d *G722Decoder) decodeLowerSubBand(ilow int) int {
	band := &d.lowBand

	// Block 1L: Inverse adaptive quantizer
	// Use 6-bit code directly to index the reconstruction table
	wd1 := g722LowerRQ[ilow&0x3F]
	wd2 := g722LowerILB[band.nb&0x1F]
	dlowt := (wd1 * wd2) >> 15

	// Block 2L: Compute reconstructed signal for adaptive predictor
	rlow := clampInt(band.sp+dlowt, -16384, 16383)

	// Block 3L: Adaptive predictor
	// Update zero section
	szl := 0
	for i := 6; i > 0; i-- {
		band.d[i] = band.d[i-1]
		band.sg[i] = band.sg[i-1]
		wd1 = clampInt(dlowt, -32768, 32767)
		if wd1 == 0 {
			wd2 = 0
		} else if band.sg[i] == 0 {
			if wd1 > 0 {
				wd2 = 128
			} else {
				wd2 = -128
			}
		} else {
			if (wd1 > 0) == (band.sg[i] > 0) {
				wd2 = 128
			} else {
				wd2 = -128
			}
		}
		band.b[i] = clampInt(((band.b[i]*32640)>>15)+wd2, -32768, 32767)
		szl += (band.d[i] * band.b[i]) >> 14
	}
	band.d[0] = dlowt
	if dlowt > 0 {
		band.sg[0] = 1
	} else if dlowt < 0 {
		band.sg[0] = -1
	} else {
		band.sg[0] = 0
	}

	// Update pole section
	spl := 0
	for i := 2; i > 0; i-- {
		band.r[i] = band.r[i-1]
		band.p[i] = band.p[i-1]
		wd1 = clampInt(rlow-szl, -32768, 32767)
		if wd1 == 0 {
			wd2 = 0
		} else if band.p[i] == 0 {
			wd2 = 0
		} else if (wd1 > 0) == (band.p[i] > 0) {
			wd2 = 128
		} else {
			wd2 = -128
		}
		band.a[i] = clampInt(((band.a[i]*32512)>>15)+wd2, -32768, 32767)
		spl += (band.r[i] * band.a[i]) >> 14
	}
	band.r[0] = rlow
	band.p[0] = clampInt(rlow-szl, -32768, 32767)

	// Compute predictor output
	band.sp = clampInt(szl+spl, -16384, 16383)
	band.s = rlow

	// Block 4L: Quantizer scale factor adaptation
	wd1 = (band.nb * 32127) >> 15
	band.nb = wd1 + g722LowerWL[(ilow>>2)&0x07]
	if band.nb < 0 {
		band.nb = 0
	} else if band.nb > 18432 {
		band.nb = 18432
	}

	return rlow
}

// decodeHigherSubBand decodes the higher sub-band ADPCM
func (d *G722Decoder) decodeHigherSubBand(ihigh int) int {
	band := &d.highBand

	// Block 1H: Inverse adaptive quantizer
	wd1 := g722HigherIH[ihigh]
	wd2 := g722LowerILB[band.nb&0x1F]
	dhigh := (wd1 * wd2) >> 15

	// Block 2H: Compute reconstructed signal
	rhigh := clampInt(band.sp+dhigh, -16384, 16383)

	// Block 3H: Adaptive predictor (simplified for higher band)
	// Zero section
	szh := 0
	for i := 6; i > 0; i-- {
		band.d[i] = band.d[i-1]
		band.sg[i] = band.sg[i-1]
		if dhigh == 0 {
			wd2 = 0
		} else if band.sg[i] == 0 {
			if dhigh > 0 {
				wd2 = 128
			} else {
				wd2 = -128
			}
		} else if (dhigh > 0) == (band.sg[i] > 0) {
			wd2 = 128
		} else {
			wd2 = -128
		}
		band.b[i] = clampInt(((band.b[i]*32640)>>15)+wd2, -32768, 32767)
		szh += (band.d[i] * band.b[i]) >> 14
	}
	band.d[0] = dhigh
	if dhigh > 0 {
		band.sg[0] = 1
	} else if dhigh < 0 {
		band.sg[0] = -1
	} else {
		band.sg[0] = 0
	}

	// Pole section
	sph := 0
	for i := 2; i > 0; i-- {
		band.r[i] = band.r[i-1]
		band.p[i] = band.p[i-1]
		wd1 = clampInt(rhigh-szh, -32768, 32767)
		if wd1 == 0 {
			wd2 = 0
		} else if band.p[i] == 0 {
			wd2 = 0
		} else if (wd1 > 0) == (band.p[i] > 0) {
			wd2 = 128
		} else {
			wd2 = -128
		}
		band.a[i] = clampInt(((band.a[i]*32512)>>15)+wd2, -32768, 32767)
		sph += (band.r[i] * band.a[i]) >> 14
	}
	band.r[0] = rhigh
	band.p[0] = clampInt(rhigh-szh, -32768, 32767)

	band.sp = clampInt(szh+sph, -16384, 16383)
	band.s = rhigh

	// Block 4H: Scale factor adaptation
	wd1 = (band.nb * 32127) >> 15
	band.nb = wd1 + g722HigherWH[ihigh&0x03]
	if band.nb < 0 {
		band.nb = 0
	} else if band.nb > 22528 {
		band.nb = 22528
	}

	return rhigh
}

// qmfSynthesis performs QMF synthesis to combine sub-bands
func (d *G722Decoder) qmfSynthesis(rlow, rhigh int) (int, int) {
	// Shift signal history
	for i := 23; i > 1; i-- {
		d.qmfSignalHistory[i] = d.qmfSignalHistory[i-2]
	}

	// Add new samples to history
	d.qmfSignalHistory[1] = rlow + rhigh
	d.qmfSignalHistory[0] = rlow - rhigh

	// Apply QMF synthesis filter
	xout1 := 0
	xout2 := 0
	for i := 0; i < 12; i++ {
		xout2 += d.qmfSignalHistory[2*i] * g722QMFCoeffs[i]
		xout1 += d.qmfSignalHistory[2*i+1] * g722QMFCoeffs[11-i]
	}

	return xout1 >> 11, xout2 >> 11
}

// =============================================================================
// Opus Decoder – backed by libopus via hraban/opus CGo bindings
// =============================================================================

// OpusStreamDecoder wraps a persistent libopus decoder that must survive across
// RTP packets. Opus is a predictive codec: LPC coefficients, pitch state and
// energy envelope are carried across frame boundaries. A new decoder per packet
// discards that state and produces crackling noise at every 20 ms boundary.
type OpusStreamDecoder struct {
	dec *opus.Decoder
	pcm []int16 // reusable decode buffer (120 ms @ 48 kHz)
}

// NewOpusStreamDecoder creates a persistent mono Opus decoder at 48 kHz.
func NewOpusStreamDecoder() *OpusStreamDecoder {
	dec, err := opus.NewDecoder(48000, 1)
	if err != nil {
		// opus.NewDecoder only fails on invalid parameters; panic is appropriate.
		panic(fmt.Sprintf("opus.NewDecoder: %v", err))
	}
	return &OpusStreamDecoder{
		dec: dec,
		pcm: make([]int16, 5760), // 120 ms max frame @ 48 kHz, mono
	}
}

// Decode decodes one Opus RTP payload into 16-bit LE mono PCM at 48 kHz.
func (d *OpusStreamDecoder) Decode(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("empty Opus payload")
	}
	n, err := d.dec.Decode(payload, d.pcm)
	if err != nil {
		return nil, fmt.Errorf("opus decode: %w", err)
	}
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(d.pcm[i]))
	}
	return out, nil
}

// Close is a no-op; libopus decoders are freed by the GC.
func (d *OpusStreamDecoder) Close() {}

// decodeOpusPacket is kept for callers that do not have a persistent decoder
// (e.g. one-shot conversions outside the RTP path). Avoid in hot paths.
func decodeOpusPacket(payload []byte, _ CodecInfo) ([]byte, error) {
	d := NewOpusStreamDecoder()
	return d.Decode(payload)
}


// =============================================================================
// Helper functions
// =============================================================================

func clampInt(val, minVal, maxVal int) int {
	if val < minVal {
		return minVal
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

func clampInt16(val int) int16 {
	if val > 32767 {
		return 32767
	}
	if val < -32768 {
		return -32768
	}
	return int16(val)
}
