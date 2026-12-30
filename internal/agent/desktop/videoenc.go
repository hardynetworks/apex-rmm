package desktop

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// VideoEncoder turns BGRA frames into H.264 (Annex B, one access unit per call). There are two
// kinds: the GPU's own encoder (hwenc_windows.go: Media Foundation, which reaches NVIDIA NVENC,
// Intel Quick Sync and AMD AMF; hwenc_linux.go: VA-API for Intel and AMD) and OpenH264 in
// software. The GPU is preferred: it takes the encoding load off the remote computer's CPU.
type VideoEncoder interface {
	Size() (w, h int)
	SetRate(bitrate int, fps float64)
	ForceKeyframe()
	// Encode returns the bitstream for f (nil when nothing came out this time) and whether it is
	// a keyframe.
	Encode(f *Frame, tsMillis int64) ([]byte, bool, error)
	Close()
	Name() string
	Hardware() bool
}

// Encoder choices sent by the viewer (Stream → Encoder).
const (
	EncAuto     = ""   // the GPU when it works, else software
	EncHardware = "hw" // same as auto, kept apart so the viewer can show what it asked for
	EncSoftware = "sw"
)

var hwState struct {
	sync.Mutex
	probed    bool
	name      string // the GPU encoder found by the probe
	probeErr  error
	broken    error // the GPU encoder failed: use software for a while
	brokenAt  time.Time
	brokenFor time.Duration
}

// HardwareEncoder reports the GPU encoder this computer has, if any. The answer is cached.
func HardwareEncoder() (string, error) {
	if os.Getenv("APEX_NO_HWENC") != "" {
		return "", errors.New("turned off with APEX_NO_HWENC")
	}
	hwState.Lock()
	defer hwState.Unlock()
	if !hwState.probed {
		hwState.probed = true
		hwState.name, hwState.probeErr = probeHWEncoder()
		if hwState.probeErr == nil {
			log.Printf("hardware video encoder: %s", hwState.name)
		}
	}
	if hwState.probeErr != nil {
		return "", hwState.probeErr
	}
	if hwState.broken != nil && time.Since(hwState.brokenAt) < hwState.brokenFor {
		return "", hwState.broken
	}
	return hwState.name, nil
}

// markHWBroken stops using the GPU encoder for a while after it failed. Repeated failures keep
// it off longer (up to a day), so a driver that can't do it isn't retried for every session.
func markHWBroken(err error) {
	hwState.Lock()
	defer hwState.Unlock()
	if hwState.broken != nil && time.Since(hwState.brokenAt) < 2*hwState.brokenFor {
		hwState.brokenFor = min(2*hwState.brokenFor, 24*time.Hour)
	} else {
		hwState.brokenFor = 10 * time.Minute
	}
	hwState.broken, hwState.brokenAt = err, time.Now()
	log.Printf("hardware video encoder: %v; using OpenH264 for %s", err, hwState.brokenFor)
}

// videoAvailable reports whether this computer can send video at all, and if not, why.
func videoAvailable() (bool, string) {
	if _, err := HardwareEncoder(); err == nil {
		return true, "ready"
	}
	lib, status := VideoCodec()
	return lib != nil, status
}

// NewVideoEncoder makes an encoder for w x h (rounded down to even): the GPU's when pref allows
// and it works, else OpenH264.
func NewVideoEncoder(pref string, w, h, bitrate int, fps float64) (VideoEncoder, error) {
	w, h = w&^1, h&^1
	if w < 16 || h < 16 {
		return nil, errors.New("screen too small for video")
	}
	if pref != EncSoftware {
		if _, err := HardwareEncoder(); err == nil {
			e, err := NewHardwareEncoder(w, h, bitrate, fps)
			if err == nil {
				return e, nil
			}
			markHWBroken(err)
		}
	}
	lib, status := VideoCodec()
	if lib == nil {
		return nil, fmt.Errorf("encoder not available: %s", status)
	}
	return NewH264Encoder(lib, w, h, bitrate, fps)
}

// NewHardwareEncoder opens the GPU encoder directly (no fallback; used by the test tool).
func NewHardwareEncoder(w, h, bitrate int, fps float64) (VideoEncoder, error) {
	if os.Getenv("APEX_NO_HWENC") != "" {
		return nil, errors.New("turned off with APEX_NO_HWENC")
	}
	return newHWEncoder(w&^1, h&^1, bitrate, fps)
}

// --- Annex B helpers ---

// nalUnits calls fn for each NAL unit (without its start code) in an Annex B stream.
func nalUnits(b []byte, fn func(nal []byte)) {
	start := -1
	for i := 0; i+2 < len(b); {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && b[end-1] == 0 {
					end--
				}
				fn(b[start:end])
			}
			i += 3
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(b) {
		fn(b[start:])
	}
}

// isAnnexB reports whether b starts with a start code.
func isAnnexB(b []byte) bool {
	return len(b) > 4 && b[0] == 0 && b[1] == 0 && (b[2] == 1 || (b[2] == 0 && b[3] == 1))
}

// nalTypes returns which NAL unit types b holds (bit n set for type n).
func nalTypes(b []byte) uint32 {
	var t uint32
	nalUnits(b, func(n []byte) {
		if len(n) > 0 {
			t |= 1 << (n[0] & 31)
		}
	})
	return t
}

const (
	nalIDR = 5
	nalSPS = 7
	nalPPS = 8
)

// --- SPS / PPS writer (for the VA-API encoder, which takes its headers from us) ---

type bitWriter struct {
	b    []byte
	cur  byte
	bits int
}

func (w *bitWriter) u(n int, v uint32) {
	for i := n - 1; i >= 0; i-- {
		w.cur = w.cur<<1 | byte(v>>i&1)
		w.bits++
		if w.bits == 8 {
			w.b = append(w.b, w.cur)
			w.cur, w.bits = 0, 0
		}
	}
}

func (w *bitWriter) ue(v uint32) {
	v++
	n := 0
	for t := v; t > 1; t >>= 1 {
		n++
	}
	w.u(n, 0)
	w.u(n+1, v)
}

func (w *bitWriter) se(v int32) {
	if v > 0 {
		w.ue(uint32(2*v - 1))
	} else {
		w.ue(uint32(-2 * v))
	}
}

// trailing writes rbsp_trailing_bits and returns the RBSP.
func (w *bitWriter) trailing() []byte {
	w.u(1, 1)
	for w.bits != 0 {
		w.u(1, 0)
	}
	return w.b
}

// nal wraps an RBSP in a start code and NAL header, adding emulation prevention bytes.
func nal(refIdc, typ byte, rbsp []byte) []byte {
	out := []byte{0, 0, 0, 1, refIdc<<5 | typ}
	zeros := 0
	for _, c := range rbsp {
		if zeros >= 2 && c <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// h264Params are the stream settings shared by the SPS/PPS we write and the slice headers the
// GPU writes, so the two always agree.
type h264Params struct {
	profile        int // 66 (constrained baseline), 77 or 100
	level          int
	mbW, mbH       int // picture size in macroblocks
	cropR, cropB   int // cropping, in chroma samples (2 luma pixels)
	log2MaxFrameN  int // log2_max_frame_num
	cabac          bool
	picInitQP      int
	maxRefFrames   int
	deblockControl bool
}

func (p h264Params) sps() []byte {
	w := &bitWriter{}
	w.u(8, uint32(p.profile))
	switch p.profile {
	case 66:
		w.u(8, 0xc0) // constraint_set0 and set1: constrained baseline
	case 77:
		w.u(8, 0x40)
	default:
		w.u(8, 0)
	}
	w.u(8, uint32(p.level))
	w.ue(0) // seq_parameter_set_id
	if p.profile >= 100 {
		w.ue(1)   // chroma_format_idc 4:2:0
		w.ue(0)   // bit_depth_luma_minus8
		w.ue(0)   // bit_depth_chroma_minus8
		w.u(1, 0) // qpprime_y_zero_transform_bypass_flag
		w.u(1, 0) // seq_scaling_matrix_present_flag
	}
	w.ue(uint32(p.log2MaxFrameN - 4))
	w.ue(2) // pic_order_cnt_type 2: display order = decode order (no B-frames)
	w.ue(uint32(p.maxRefFrames))
	w.u(1, 0) // gaps_in_frame_num_value_allowed_flag
	w.ue(uint32(p.mbW - 1))
	w.ue(uint32(p.mbH - 1))
	w.u(1, 1) // frame_mbs_only_flag
	w.u(1, 1) // direct_8x8_inference_flag
	if p.cropR > 0 || p.cropB > 0 {
		w.u(1, 1)
		w.ue(0)
		w.ue(uint32(p.cropR))
		w.ue(0)
		w.ue(uint32(p.cropB))
	} else {
		w.u(1, 0)
	}
	w.u(1, 1) // vui_parameters_present_flag
	w.u(1, 0) // aspect_ratio_info_present_flag
	w.u(1, 0) // overscan_info_present_flag
	w.u(1, 1) // video_signal_type_present_flag
	w.u(3, 5) // video_format: unspecified
	w.u(1, 0) // video_full_range_flag: limited, like the RGB→YUV conversion
	w.u(1, 1) // colour_description_present_flag
	w.u(8, 1) // colour_primaries BT.709
	w.u(8, 1) // transfer_characteristics BT.709
	w.u(8, 1) // matrix_coefficients BT.709
	w.u(1, 0) // chroma_loc_info_present_flag
	w.u(1, 0) // timing_info_present_flag
	w.u(1, 0) // nal_hrd_parameters_present_flag
	w.u(1, 0) // vcl_hrd_parameters_present_flag
	w.u(1, 0) // pic_struct_present_flag
	w.u(1, 1) // bitstream_restriction_flag: tells decoders no frame is held back
	w.u(1, 1) // motion_vectors_over_pic_boundaries_flag
	w.ue(0)   // max_bytes_per_pic_denom
	w.ue(0)   // max_bits_per_mb_denom
	w.ue(15)  // log2_max_mv_length_horizontal
	w.ue(15)  // log2_max_mv_length_vertical
	w.ue(0)   // max_num_reorder_frames
	w.ue(uint32(p.maxRefFrames))
	return nal(3, nalSPS, w.trailing())
}

func (p h264Params) pps() []byte {
	w := &bitWriter{}
	w.ue(0) // pic_parameter_set_id
	w.ue(0) // seq_parameter_set_id
	w.u(1, b2u(p.cabac))
	w.u(1, 0) // bottom_field_pic_order_in_frame_present_flag
	w.ue(0)   // num_slice_groups_minus1
	w.ue(0)   // num_ref_idx_l0_default_active_minus1
	w.ue(0)   // num_ref_idx_l1_default_active_minus1
	w.u(1, 0) // weighted_pred_flag
	w.u(2, 0) // weighted_bipred_idc
	w.se(int32(p.picInitQP - 26))
	w.se(0) // pic_init_qs_minus26
	w.se(0) // chroma_qp_index_offset
	w.u(1, b2u(p.deblockControl))
	w.u(1, 0) // constrained_intra_pred_flag
	w.u(1, 0) // redundant_pic_cnt_present_flag
	if p.profile >= 100 {
		w.u(1, 0) // transform_8x8_mode_flag
		w.u(1, 0) // pic_scaling_matrix_present_flag
		w.se(0)   // second_chroma_qp_index_offset
	}
	return nal(3, nalPPS, w.trailing())
}

func b2u(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// h264Level picks the lowest level that allows mbs macroblocks per frame at fps.
func h264Level(mbs int, fps float64) int {
	rate := float64(mbs) * fps
	for _, l := range []struct {
		level, frame int
		rate         float64
	}{{31, 3600, 108000}, {32, 5120, 216000}, {40, 8192, 245760}, {42, 8704, 522240}, {50, 22080, 589824}, {51, 36864, 983040}, {52, 36864, 2073600}} {
		if mbs <= l.frame && rate <= l.rate {
			return l.level
		}
	}
	return 52
}

// currentEncoder names the encoder of the latest session, for the viewer's stats.
var currentEncoder atomicString

type atomicString struct{ v atomic.Value }

func (a *atomicString) Store(s string) { a.v.Store(s) }
func (a *atomicString) Load() string {
	s, _ := a.v.Load().(string)
	return s
}

// hwUsable reports whether the GPU encoder can be used right now.
func hwUsable() bool {
	_, err := HardwareEncoder()
	return err == nil
}

// hwInfo describes the GPU encoder (or why there is none) for the viewer's stats.
func hwInfo() string {
	name, err := HardwareEncoder()
	if err != nil {
		return "unavailable: " + err.Error()
	}
	return name
}

// OpenScreen opens the screen capturer (used by the encoder test tool).
func OpenScreen() (Screen, error) { return openScreen() }
