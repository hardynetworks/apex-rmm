//go:build windows

package desktop

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

// Hardware H.264 encoding on Windows through Media Foundation. Every GPU vendor ships an H.264
// encoder MFT with its driver (NVIDIA NVENC, Intel Quick Sync, AMD AMF/VCN), so one code path
// covers all three. The MFTs are COM objects; they are driven here with plain syscalls (no cgo),
// all from one OS thread per encoder. Frames go in as NV12 in system memory and the driver
// uploads them to the GPU.

type mfGUID struct {
	d1     uint32
	d2, d3 uint16
	d4     [8]byte
}

var mfBase = [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}

// GUIDs from mfapi.h, mftransform.h, mfobjects.h and codecapi.h. Package-level, so pointers to
// them stay valid during calls.
var (
	mfCatVideoEncoder = mfGUID{0xf79eac7d, 0xe545, 0x4387, [8]byte{0xbd, 0xee, 0xd6, 0x47, 0xd7, 0xbd, 0xe4, 0x2a}}
	mfVideo           = mfGUID{0x73646976, 0x0000, 0x0010, mfBase}
	mfNV12            = mfGUID{0x3231564e, 0x0000, 0x0010, mfBase}
	mfH264            = mfGUID{0x34363248, 0x0000, 0x0010, mfBase}

	mtMajorType     = mfGUID{0x48eba18e, 0xf8c9, 0x4687, [8]byte{0xbf, 0x11, 0x0a, 0x74, 0xc9, 0xf9, 0x6a, 0x8f}}
	mtSubtype       = mfGUID{0xf7e34c9a, 0x42e8, 0x4714, [8]byte{0xb7, 0x4b, 0xcb, 0x29, 0xd7, 0x2c, 0x35, 0xe5}}
	mtFrameSize     = mfGUID{0x1652c33d, 0xd6b2, 0x4012, [8]byte{0xb8, 0x34, 0x72, 0x03, 0x08, 0x49, 0xa3, 0x7d}}
	mtFrameRate     = mfGUID{0xc459a2e8, 0x3d2c, 0x4e44, [8]byte{0xb1, 0x32, 0xfe, 0xe5, 0x15, 0x6c, 0x7b, 0xb0}}
	mtAvgBitrate    = mfGUID{0x20332624, 0xfb0d, 0x4d9e, [8]byte{0xbd, 0x0d, 0xcb, 0xf6, 0x78, 0x6c, 0x10, 0x2e}}
	mtInterlace     = mfGUID{0xe2724bb8, 0xe676, 0x4806, [8]byte{0xb4, 0xb2, 0xa8, 0xd6, 0xef, 0xb4, 0x4c, 0xcd}}
	mtPixelAspect   = mfGUID{0xc6376a1e, 0x8d0a, 0x4027, [8]byte{0xbe, 0x45, 0x6d, 0x9a, 0x0a, 0xd3, 0x9b, 0xb6}}
	mtProfile       = mfGUID{0xad76a80b, 0x2d5c, 0x4e0b, [8]byte{0xb3, 0x75, 0x64, 0xe5, 0x20, 0x13, 0x70, 0x36}}
	mtPrimaries     = mfGUID{0xdbfbe4d7, 0x0740, 0x4ee0, [8]byte{0x81, 0x92, 0x85, 0x0a, 0xb0, 0xe2, 0x19, 0x35}}
	mtYUVMatrix     = mfGUID{0x3e23d450, 0x2c75, 0x4d25, [8]byte{0xa0, 0x0e, 0xb9, 0x16, 0x70, 0xd1, 0x23, 0x27}}
	mtTransfer      = mfGUID{0x5fb0fce9, 0xbe5c, 0x4935, [8]byte{0xa8, 0x11, 0xec, 0x83, 0x8f, 0x8e, 0xed, 0x93}}
	mtNominalRange  = mfGUID{0xc21b8ee5, 0xb956, 0x4071, [8]byte{0x8d, 0xaf, 0x32, 0x5e, 0xdf, 0x5c, 0xab, 0x11}}
	mtDefaultStride = mfGUID{0x644b4e48, 0x1e02, 0x4516, [8]byte{0xb0, 0xeb, 0xc0, 0x1c, 0xa9, 0xd4, 0x9a, 0xc6}}
	mtSeqHeader     = mfGUID{0x3c036de7, 0x3ad0, 0x4c9e, [8]byte{0x92, 0x16, 0xee, 0x6d, 0x6a, 0xc2, 0x1c, 0xb3}}

	mfAttrAsync       = mfGUID{0xf81a699a, 0x649a, 0x497d, [8]byte{0x8c, 0x73, 0x29, 0xf8, 0xfe, 0xd6, 0xad, 0x7a}}
	mfAttrAsyncUnlock = mfGUID{0xe5666d6b, 0x3422, 0x4eb6, [8]byte{0xa4, 0x21, 0xda, 0x7d, 0xb1, 0xf8, 0xe2, 0x07}}
	mfAttrLowLatency  = mfGUID{0x9c27891a, 0xed7a, 0x40e1, [8]byte{0x88, 0xe8, 0xb2, 0x27, 0x27, 0xa0, 0x24, 0xee}}
	mfAttrName        = mfGUID{0x314ffbae, 0x5b41, 0x4c95, [8]byte{0x9c, 0x19, 0x4e, 0x7d, 0x58, 0x6f, 0xac, 0xe3}}
	mfAttrVendor      = mfGUID{0x3aecb0cc, 0x035b, 0x4bcc, [8]byte{0x81, 0x85, 0x2b, 0x8d, 0x55, 0x1e, 0xf3, 0xaf}}
	mfCleanPoint      = mfGUID{0x9cdf01d8, 0xa0f0, 0x43ba, [8]byte{0xb0, 0x77, 0xea, 0xa0, 0x6c, 0xbd, 0x72, 0x8a}}

	iidTransform = mfGUID{0xbf94c121, 0x5b05, 0x4e6f, [8]byte{0x80, 0x00, 0xba, 0x59, 0x89, 0x61, 0x41, 0x4d}}
	iidCodecAPI  = mfGUID{0x901db4c7, 0x31ce, 0x41a2, [8]byte{0x85, 0xdc, 0x8f, 0xa0, 0xbf, 0x41, 0xb8, 0xda}}
	iidEventGen  = mfGUID{0x2cd0bd52, 0xbcd5, 0x4b89, [8]byte{0xb6, 0x2c, 0xea, 0xdc, 0x0c, 0x03, 0x1e, 0x7d}}

	capiRateControl = mfGUID{0x1c0608e9, 0x370c, 0x4710, [8]byte{0x8a, 0x58, 0xcb, 0x61, 0x81, 0xc4, 0x24, 0x23}}
	capiMeanBitRate = mfGUID{0xf7222374, 0x2144, 0x4815, [8]byte{0xb5, 0x50, 0xa3, 0x7f, 0x8e, 0x12, 0xee, 0x52}}
	capiBufferSize  = mfGUID{0x0db96574, 0xb6a4, 0x4c8b, [8]byte{0x81, 0x06, 0x37, 0x73, 0xde, 0x03, 0x10, 0xcd}}
	capiLowLatency  = mfGUID{0x9c27891a, 0xed7a, 0x40e1, [8]byte{0x88, 0xe8, 0xb2, 0x27, 0x27, 0xa0, 0x24, 0xee}}
	capiForceKey    = mfGUID{0x398c1b98, 0x8353, 0x475a, [8]byte{0x9e, 0xf2, 0x8f, 0x26, 0x5d, 0x26, 0x03, 0x45}}
	capiGOPSize     = mfGUID{0x95f31b26, 0x95a4, 0x41aa, [8]byte{0x93, 0x03, 0x24, 0x6a, 0x7f, 0xc6, 0xee, 0xf1}}
	capiBFrames     = mfGUID{0x8d390aac, 0xdc5c, 0x4200, [8]byte{0xb5, 0x7f, 0x81, 0x4d, 0x04, 0xba, 0xba, 0xb2}}
	capiMaxQP       = mfGUID{0x3daf6f66, 0xa6a7, 0x45e0, [8]byte{0xa8, 0xe5, 0xf2, 0x74, 0x3f, 0x46, 0xa3, 0xa2}}

	// MFT_REGISTER_TYPE_INFO for MFTEnumEx: NV12 in, H.264 out.
	mfEnumIn  = [2]mfGUID{mfVideo, mfNV12}
	mfEnumOut = [2]mfGUID{mfVideo, mfH264}
)

// COM vtable slots (checked against the mingw-w64 headers).
const (
	slotQueryInterface = 0
	slotAddRef         = 1
	slotRelease        = 2

	// IMFAttributes (also the start of IMFActivate, IMFMediaType, IMFSample, IMFMediaEvent)
	attrGetUINT32          = 7
	attrGetAllocatedString = 13
	attrGetAllocatedBlob   = 16
	attrSetUINT32          = 21
	attrSetUINT64          = 22
	attrSetGUID            = 24

	activateActivateObject = 33
	activateShutdownObject = 34

	eventGetType = 33

	sampleSetSampleTime     = 36
	sampleSetSampleDuration = 38
	sampleConvertToContig   = 41
	sampleAddBuffer         = 42

	bufferLock             = 3
	bufferUnlock           = 4
	bufferSetCurrentLength = 6

	tfGetOutputStreamInfo    = 7
	tfGetAttributes          = 8
	tfGetOutputAvailableType = 14
	tfSetInputType           = 15
	tfSetOutputType          = 16
	tfGetOutputCurrentType   = 18
	tfProcessMessage         = 23
	tfProcessInput           = 24
	tfProcessOutput          = 25

	eventGenGetEvent = 3

	codecSetValue = 9
)

const (
	mfVersion             = 0x00020070
	mftEnumHardware       = 0x04
	mftEnumSortAndFilter  = 0x40
	mftProvidesSamples    = 0x100
	mftCanProvideSamples  = 0x200
	mftMsgBeginStreaming  = 0x10000000
	mftMsgEndStreaming    = 0x10000001
	mftMsgStartOfStream   = 0x10000003
	meTransformNeedInput  = 601
	meTransformHaveOutput = 602
	mfEventNoWait         = 1

	hrNoEventsAvailable = 0xC00D3E80
	hrNeedMoreInput     = 0xC00D6D72
	hrStreamChange      = 0xC00D6D61
	hrNotAccepting      = 0xC00D36B5

	vtUI4  = 19
	vtBool = 11

	rateControlCBR = 0
)

var (
	modMfplat             = syscall.NewLazyDLL("mfplat.dll")
	modOle32              = syscall.NewLazyDLL("ole32.dll")
	procMFStartup         = modMfplat.NewProc("MFStartup")
	procMFShutdown        = modMfplat.NewProc("MFShutdown")
	procMFTEnumEx         = modMfplat.NewProc("MFTEnumEx")
	procMFCreateMediaType = modMfplat.NewProc("MFCreateMediaType")
	procMFCreateSample    = modMfplat.NewProc("MFCreateSample")
	procMFCreateMemoryBuf = modMfplat.NewProc("MFCreateMemoryBuffer")
	procCoInitializeEx    = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize    = modOle32.NewProc("CoUninitialize")
	procCoTaskMemFree     = modOle32.NewProc("CoTaskMemFree")
)

func hrFailed[T uint32 | uintptr](hr T) bool { return int32(uint32(hr)) < 0 }

func hrErr[T uint32 | uintptr](what string, hr T) error {
	return fmt.Errorf("%s failed (0x%08X)", what, uint32(hr))
}

func mfCall(p *syscall.LazyProc, args ...uintptr) uintptr {
	r, _, _ := p.Call(args...)
	return r
}

// mfOut holds out-parameters. It lives on the heap (inside mfThread), so the addresses passed
// to Media Foundation can't move while a call runs.
type mfOut struct {
	p, p2   uintptr
	u, u2   uint32
	n       uint32
	variant [24]byte // VARIANT
	odb     [32]byte // MFT_OUTPUT_DATA_BUFFER
	info    [12]byte // MFT_OUTPUT_STREAM_INFO
}

// mfThread runs Media Foundation calls on one locked OS thread with COM initialised.
type mfThread struct {
	calls chan func()
	out   *mfOut
}

func newMFThread() (*mfThread, error) {
	if err := modMfplat.Load(); err != nil {
		return nil, errors.New("Media Foundation isn't installed (Windows N without the Media Feature Pack?)")
	}
	t := &mfThread{calls: make(chan func()), out: new(mfOut)}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread is discarded with its COM state
		mfCall(procCoInitializeEx, 0, 0)
		if hr := mfCall(procMFStartup, mfVersion, 0); hrFailed(hr) {
			ready <- hrErr("MFStartup", hr)
			return
		}
		ready <- nil
		for f := range t.calls {
			f()
		}
		mfCall(procMFShutdown)
		mfCall(procCoUninitialize)
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return t, nil
}

func (t *mfThread) do(f func() error) (err error) {
	done := make(chan struct{})
	t.calls <- func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("media foundation: %v", r)
			}
		}()
		err = f()
	}
	<-done
	return err
}

func (t *mfThread) stop() { close(t.calls) }

// enumEncoders lists the hardware H.264 encoder MFTs, best first. The caller releases them and
// frees the array (freeActivates).
func (t *mfThread) enumEncoders() ([]uintptr, uintptr, error) {
	o := t.out
	o.p, o.n = 0, 0
	hr := mfCall(procMFTEnumEx, uintptr(unsafe.Pointer(&mfCatVideoEncoder)), mftEnumHardware|mftEnumSortAndFilter,
		uintptr(unsafe.Pointer(&mfEnumIn)), uintptr(unsafe.Pointer(&mfEnumOut)), uintptr(unsafe.Pointer(&o.p)), uintptr(unsafe.Pointer(&o.n)))
	if hrFailed(hr) {
		return nil, 0, hrErr("MFTEnumEx", hr)
	}
	arr, n := o.p, int(o.n)
	acts := make([]uintptr, n)
	for i := range acts {
		acts[i] = *(*uintptr)(ptrFrom(arr + uintptr(i)*unsafe.Sizeof(uintptr(0))))
	}
	return acts, arr, nil
}

func freeActivates(acts []uintptr, arr uintptr) {
	for _, a := range acts {
		comRelease(a)
	}
	if arr != 0 {
		mfCall(procCoTaskMemFree, arr)
	}
}

// attrString reads a string attribute ("" if missing).
func (t *mfThread) attrString(obj uintptr, key *mfGUID) string {
	o := t.out
	o.p, o.u = 0, 0
	if hr := comCall(obj, attrGetAllocatedString, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&o.p)), uintptr(unsafe.Pointer(&o.u))); hrFailed(hr) || o.p == 0 {
		return ""
	}
	s := string(utf16.Decode(unsafe.Slice((*uint16)(ptrFrom(o.p)), o.u)))
	mfCall(procCoTaskMemFree, o.p)
	return s
}

func encoderLabel(name, vendor string) string {
	if name == "" {
		name = "GPU H.264 encoder"
	}
	switch {
	case strings.Contains(vendor, "10DE"):
		name += " (NVIDIA NVENC)"
	case strings.Contains(vendor, "8086"):
		name += " (Intel Quick Sync)"
	case strings.Contains(vendor, "1002"), strings.Contains(vendor, "1022"):
		name += " (AMD)"
	}
	return name
}

func probeHWEncoder() (string, error) {
	t, err := newMFThread()
	if err != nil {
		return "", err
	}
	defer t.stop()
	var name string
	err = t.do(func() error {
		acts, arr, err := t.enumEncoders()
		if err != nil {
			return err
		}
		defer freeActivates(acts, arr)
		if len(acts) == 0 {
			return errors.New("no hardware H.264 encoder (no GPU, or its driver has no Media Foundation encoder)")
		}
		name = encoderLabel(t.attrString(acts[0], &mfAttrName), t.attrString(acts[0], &mfAttrVendor))
		return nil
	})
	return name, err
}

type mfOutput struct {
	data []byte
	key  bool
}

type mfEncoder struct {
	t        *mfThread
	act, tf  uintptr // IMFActivate, IMFTransform
	capi     uintptr // ICodecAPI (may be 0)
	events   uintptr // IMFMediaEventGenerator (async MFTs)
	name     string
	w, h     int
	bitrate  int
	fps      float64
	async    bool
	needIn   int
	provides bool   // the MFT allocates output samples
	outSize  uint32 // output buffer size when we allocate
	seqHdr   []byte // SPS/PPS from the output type, for keyframes that lack them
	forceKey bool
	nv12     []byte
	queue    []mfOutput
	ts       int64
}

func newHWEncoder(w, h, bitrate int, fps float64) (VideoEncoder, error) {
	if w < 64 || h < 64 {
		return nil, errors.New("picture too small for the hardware encoder")
	}
	t, err := newMFThread()
	if err != nil {
		return nil, err
	}
	e := &mfEncoder{t: t, w: w, h: h, bitrate: bitrate, fps: fps, nv12: make([]byte, w*h*3/2)}
	err = t.do(func() error {
		acts, arr, err := t.enumEncoders()
		if err != nil {
			return err
		}
		defer freeActivates(acts, arr)
		if len(acts) == 0 {
			return errors.New("no hardware H.264 encoder")
		}
		var errs []string
		for _, a := range acts {
			name := encoderLabel(t.attrString(a, &mfAttrName), t.attrString(a, &mfAttrVendor))
			if err := e.open(a); err != nil {
				errs = append(errs, name+": "+err.Error())
				continue
			}
			comCall(a, slotAddRef)
			e.act, e.name = a, name
			return nil
		}
		return errors.New(strings.Join(errs, "; "))
	})
	if err != nil {
		t.stop()
		return nil, err
	}
	return e, nil
}

// open activates one encoder MFT and configures it; on failure everything is released.
func (e *mfEncoder) open(act uintptr) (err error) {
	o := e.t.out
	o.p = 0
	if hr := comCall(act, activateActivateObject, uintptr(unsafe.Pointer(&iidTransform)), uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
		return hrErr("ActivateObject", hr)
	}
	e.tf = o.p
	defer func() {
		if err != nil {
			e.release()
			comCall(act, activateShutdownObject)
		}
	}()

	// Hardware MFTs are asynchronous: unlock that mode, and ask for low latency.
	o.p = 0
	if hr := comCall(e.tf, tfGetAttributes, uintptr(unsafe.Pointer(&o.p))); !hrFailed(hr) && o.p != 0 {
		attrs := o.p
		o.u = 0
		comCall(attrs, attrGetUINT32, uintptr(unsafe.Pointer(&mfAttrAsync)), uintptr(unsafe.Pointer(&o.u)))
		e.async = o.u != 0
		if e.async {
			if hr := comCall(attrs, attrSetUINT32, uintptr(unsafe.Pointer(&mfAttrAsyncUnlock)), 1); hrFailed(hr) {
				comRelease(attrs)
				return hrErr("unlock async MFT", hr)
			}
		}
		comCall(attrs, attrSetUINT32, uintptr(unsafe.Pointer(&mfAttrLowLatency)), 1)
		comRelease(attrs)
	}
	o.p = 0
	if hr := comCall(e.tf, slotQueryInterface, uintptr(unsafe.Pointer(&iidCodecAPI)), uintptr(unsafe.Pointer(&o.p))); !hrFailed(hr) {
		e.capi = o.p
	}
	// Encoder settings; not every driver takes every one, which is fine.
	e.setCodec(&capiRateControl, vtUI4, rateControlCBR)
	e.setCodec(&capiMeanBitRate, vtUI4, uint32(e.bitrate))
	e.setCodec(&capiBufferSize, vtUI4, uint32(e.bitrate/2)) // half a second: little queueing
	e.setCodec(&capiLowLatency, vtBool, 1)
	e.setCodec(&capiBFrames, vtUI4, 0)
	e.setCodec(&capiGOPSize, vtUI4, 0xFFFF) // keyframes only when the viewer asks
	e.setCodec(&capiMaxQP, vtUI4, 48)       // like OpenH264: past this, text turns to mush

	// Output type first (encoders want it before the input type). Constrained baseline decodes
	// everywhere; fall back to Main or High for drivers that don't offer it.
	var lastHR uint32
	set := false
	for _, profile := range []uint32{66, 77, 100} {
		mt, err := e.videoType(&mfH264)
		if err != nil {
			return err
		}
		comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtAvgBitrate)), uintptr(e.bitrate))
		comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtProfile)), uintptr(profile))
		lastHR = comCall(e.tf, tfSetOutputType, 0, mt, 0)
		comRelease(mt)
		if !hrFailed(lastHR) {
			set = true
			break
		}
	}
	if !set {
		return hrErr(fmt.Sprintf("SetOutputType %dx%d", e.w, e.h), lastHR)
	}
	mt, err := e.videoType(&mfNV12)
	if err != nil {
		return err
	}
	comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtDefaultStride)), uintptr(e.w))
	hr := comCall(e.tf, tfSetInputType, 0, mt, 0)
	comRelease(mt)
	if hrFailed(hr) {
		return hrErr("SetInputType NV12", hr)
	}
	e.streamInfo()
	e.loadSeqHeader()
	if e.async {
		o.p = 0
		if hr := comCall(e.tf, slotQueryInterface, uintptr(unsafe.Pointer(&iidEventGen)), uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
			return hrErr("event generator", hr)
		}
		e.events = o.p
	}
	if hr := comCall(e.tf, tfProcessMessage, mftMsgBeginStreaming, 0); hrFailed(hr) {
		return hrErr("begin streaming", hr)
	}
	if hr := comCall(e.tf, tfProcessMessage, mftMsgStartOfStream, 0); hrFailed(hr) {
		return hrErr("start of stream", hr)
	}
	return nil
}

// videoType makes a media type for this picture size: progressive, square pixels, BT.709
// limited range (matching bgraToNV12).
func (e *mfEncoder) videoType(subtype *mfGUID) (uintptr, error) {
	o := e.t.out
	o.p = 0
	if hr := mfCall(procMFCreateMediaType, uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
		return 0, hrErr("MFCreateMediaType", hr)
	}
	mt := o.p
	fps := max(1, int(e.fps+0.5))
	comCall(mt, attrSetGUID, uintptr(unsafe.Pointer(&mtMajorType)), uintptr(unsafe.Pointer(&mfVideo)))
	comCall(mt, attrSetGUID, uintptr(unsafe.Pointer(&mtSubtype)), uintptr(unsafe.Pointer(subtype)))
	comCall(mt, attrSetUINT64, uintptr(unsafe.Pointer(&mtFrameSize)), uintptr(uint64(e.w)<<32|uint64(e.h)))
	comCall(mt, attrSetUINT64, uintptr(unsafe.Pointer(&mtFrameRate)), uintptr(uint64(fps)<<32|1))
	comCall(mt, attrSetUINT64, uintptr(unsafe.Pointer(&mtPixelAspect)), uintptr(uint64(1)<<32|1))
	comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtInterlace)), 2)    // progressive
	comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtNominalRange)), 2) // 16-235
	comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtYUVMatrix)), 1)    // BT.709
	comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtPrimaries)), 2)    // BT.709
	comCall(mt, attrSetUINT32, uintptr(unsafe.Pointer(&mtTransfer)), 5)     // BT.709
	return mt, nil
}

func (e *mfEncoder) setCodec(api *mfGUID, vt uint16, val uint32) bool {
	if e.capi == 0 {
		return false
	}
	v := &e.t.out.variant
	clear(v[:])
	binary.LittleEndian.PutUint16(v[0:], vt)
	if vt == vtBool {
		if val != 0 {
			binary.LittleEndian.PutUint16(v[8:], 0xFFFF) // VARIANT_TRUE
		}
	} else {
		binary.LittleEndian.PutUint32(v[8:], val)
	}
	return !hrFailed(comCall(e.capi, codecSetValue, uintptr(unsafe.Pointer(api)), uintptr(unsafe.Pointer(v))))
}

func (e *mfEncoder) streamInfo() {
	o := e.t.out
	clear(o.info[:])
	comCall(e.tf, tfGetOutputStreamInfo, 0, uintptr(unsafe.Pointer(&o.info)))
	flags := binary.LittleEndian.Uint32(o.info[0:])
	e.provides = flags&(mftProvidesSamples|mftCanProvideSamples) != 0
	e.outSize = max(binary.LittleEndian.Uint32(o.info[4:]), uint32(e.w*e.h*3/2))
}

func (e *mfEncoder) loadSeqHeader() {
	o := e.t.out
	o.p = 0
	if hr := comCall(e.tf, tfGetOutputCurrentType, 0, uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) || o.p == 0 {
		return
	}
	mt := o.p
	o.p2, o.u = 0, 0
	if hr := comCall(mt, attrGetAllocatedBlob, uintptr(unsafe.Pointer(&mtSeqHeader)), uintptr(unsafe.Pointer(&o.p2)), uintptr(unsafe.Pointer(&o.u))); !hrFailed(hr) && o.p2 != 0 {
		hdr := append([]byte(nil), unsafe.Slice((*byte)(ptrFrom(o.p2)), o.u)...)
		mfCall(procCoTaskMemFree, o.p2)
		if isAnnexB(hdr) {
			e.seqHdr = hdr
		}
	}
	comRelease(mt)
}

func (e *mfEncoder) release() {
	comRelease(e.events)
	comRelease(e.capi)
	comRelease(e.tf)
	e.events, e.capi, e.tf = 0, 0, 0
}

func (e *mfEncoder) Size() (int, int) { return e.w, e.h }
func (e *mfEncoder) Name() string     { return e.name + " (hardware)" }
func (e *mfEncoder) Hardware() bool   { return true }
func (e *mfEncoder) ForceKeyframe()   { e.forceKey = true }

func (e *mfEncoder) SetRate(bitrate int, fps float64) {
	e.fps = fps
	if d := bitrate - e.bitrate; d > e.bitrate/20 || -d > e.bitrate/20 {
		e.bitrate = bitrate
		_ = e.t.do(func() error {
			e.setCodec(&capiMeanBitRate, vtUI4, uint32(bitrate))
			return nil
		})
	}
}

func (e *mfEncoder) Encode(f *Frame, tsMillis int64) ([]byte, bool, error) {
	bgraToNV12(f, e.nv12[:e.w*e.h], e.nv12[e.w*e.h:], e.w, e.h, e.w)
	if tsMillis <= e.ts {
		tsMillis = e.ts + 1
	}
	e.ts = tsMillis
	var out mfOutput
	err := e.t.do(func() error {
		if err := e.input(tsMillis); err != nil {
			return err
		}
		// Hardware encoders usually finish a frame within a few milliseconds; wait that long so
		// it goes out now. If it takes longer it goes out with the next call.
		deadline := time.Now().Add(40 * time.Millisecond)
		for len(e.queue) == 0 {
			if err := e.collect(); err != nil {
				return err
			}
			if len(e.queue) > 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(500 * time.Microsecond)
		}
		if len(e.queue) > 0 {
			out = e.queue[0]
			e.queue = e.queue[1:]
		}
		return nil
	})
	return out.data, out.key, err
}

// input hands one NV12 frame to the MFT.
func (e *mfEncoder) input(tsMillis int64) error {
	o := e.t.out
	if e.forceKey {
		e.forceKey = false
		e.setCodec(&capiForceKey, vtUI4, 1)
	}
	o.p = 0
	if hr := mfCall(procMFCreateMemoryBuf, uintptr(len(e.nv12)), uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
		return hrErr("MFCreateMemoryBuffer", hr)
	}
	buf := o.p
	defer comRelease(buf)
	o.p2 = 0
	if hr := comCall(buf, bufferLock, uintptr(unsafe.Pointer(&o.p2)), 0, 0); hrFailed(hr) {
		return hrErr("lock input buffer", hr)
	}
	copy(unsafe.Slice((*byte)(ptrFrom(o.p2)), len(e.nv12)), e.nv12)
	comCall(buf, bufferUnlock)
	comCall(buf, bufferSetCurrentLength, uintptr(len(e.nv12)))
	o.p = 0
	if hr := mfCall(procMFCreateSample, uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
		return hrErr("MFCreateSample", hr)
	}
	sample := o.p
	defer comRelease(sample)
	comCall(sample, sampleAddBuffer, buf)
	comCall(sample, sampleSetSampleTime, uintptr(tsMillis*10000))
	comCall(sample, sampleSetSampleDuration, uintptr(int64(1e7/max(1, e.fps))))

	if e.async {
		deadline := time.Now().Add(time.Second)
		for e.needIn == 0 {
			if err := e.collect(); err != nil {
				return err
			}
			if e.needIn > 0 {
				break
			}
			if time.Now().After(deadline) {
				return errors.New("the hardware encoder stopped taking frames")
			}
			time.Sleep(500 * time.Microsecond)
		}
		e.needIn--
		if hr := comCall(e.tf, tfProcessInput, 0, sample, 0); hrFailed(hr) {
			return hrErr("ProcessInput", hr)
		}
		return nil
	}
	hr := comCall(e.tf, tfProcessInput, 0, sample, 0)
	if uint32(hr) == hrNotAccepting {
		if err := e.collect(); err != nil {
			return err
		}
		hr = comCall(e.tf, tfProcessInput, 0, sample, 0)
	}
	if hrFailed(hr) {
		return hrErr("ProcessInput", hr)
	}
	return nil
}

// collect handles pending events (async MFTs) or pulls output until none is left (sync MFTs).
func (e *mfEncoder) collect() error {
	o := e.t.out
	if !e.async {
		for {
			got, err := e.output()
			if err != nil || !got {
				return err
			}
		}
	}
	for {
		o.p = 0
		hr := comCall(e.events, eventGenGetEvent, mfEventNoWait, uintptr(unsafe.Pointer(&o.p)))
		if uint32(hr) == hrNoEventsAvailable {
			return nil
		}
		if hrFailed(hr) {
			return hrErr("GetEvent", hr)
		}
		ev := o.p
		o.u = 0
		comCall(ev, eventGetType, uintptr(unsafe.Pointer(&o.u)))
		typ := o.u
		comRelease(ev)
		switch typ {
		case meTransformNeedInput:
			e.needIn++
		case meTransformHaveOutput:
			if _, err := e.output(); err != nil {
				return err
			}
		}
	}
}

// output takes one encoded frame from the MFT, if there is one.
func (e *mfEncoder) output() (bool, error) {
	o := e.t.out
	clear(o.odb[:])
	if !e.provides {
		o.p = 0
		if hr := mfCall(procMFCreateMemoryBuf, uintptr(e.outSize), uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
			return false, hrErr("MFCreateMemoryBuffer", hr)
		}
		buf := o.p
		o.p = 0
		if hr := mfCall(procMFCreateSample, uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
			comRelease(buf)
			return false, hrErr("MFCreateSample", hr)
		}
		comCall(o.p, sampleAddBuffer, buf)
		comRelease(buf)
		binary.LittleEndian.PutUint64(o.odb[8:], uint64(o.p))
	}
	o.u = 0
	hr := comCall(e.tf, tfProcessOutput, 0, 1, uintptr(unsafe.Pointer(&o.odb)), uintptr(unsafe.Pointer(&o.u)))
	sample := uintptr(binary.LittleEndian.Uint64(o.odb[8:]))
	if ev := uintptr(binary.LittleEndian.Uint64(o.odb[24:])); ev != 0 {
		comRelease(ev)
	}
	defer comRelease(sample)
	switch {
	case uint32(hr) == hrNeedMoreInput:
		return false, nil
	case uint32(hr) == hrStreamChange:
		// The encoder changed its output format: take the new one.
		o.p = 0
		if hr := comCall(e.tf, tfGetOutputAvailableType, 0, 0, uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
			return false, hrErr("GetOutputAvailableType", hr)
		}
		mt := o.p
		hr := comCall(e.tf, tfSetOutputType, 0, mt, 0)
		comRelease(mt)
		if hrFailed(hr) {
			return false, hrErr("SetOutputType after a format change", hr)
		}
		e.streamInfo()
		e.loadSeqHeader()
		return true, nil
	case hrFailed(hr):
		return false, hrErr("ProcessOutput", hr)
	}
	if sample == 0 {
		return true, nil
	}
	o.u = 0
	comCall(sample, attrGetUINT32, uintptr(unsafe.Pointer(&mfCleanPoint)), uintptr(unsafe.Pointer(&o.u)))
	key := o.u != 0
	o.p = 0
	if hr := comCall(sample, sampleConvertToContig, uintptr(unsafe.Pointer(&o.p))); hrFailed(hr) {
		return false, hrErr("ConvertToContiguousBuffer", hr)
	}
	buf := o.p
	defer comRelease(buf)
	o.p2, o.u2 = 0, 0
	if hr := comCall(buf, bufferLock, uintptr(unsafe.Pointer(&o.p2)), 0, uintptr(unsafe.Pointer(&o.u2))); hrFailed(hr) {
		return false, hrErr("lock output buffer", hr)
	}
	data := append([]byte(nil), unsafe.Slice((*byte)(ptrFrom(o.p2)), o.u2)...)
	comCall(buf, bufferUnlock)
	if len(data) == 0 {
		return true, nil
	}
	if !isAnnexB(data) {
		return false, errors.New("the hardware encoder's output isn't an H.264 byte stream")
	}
	types := nalTypes(data)
	key = key || types&(1<<nalIDR) != 0
	if key && types&(1<<nalSPS) == 0 && len(e.seqHdr) > 0 {
		data = append(append([]byte(nil), e.seqHdr...), data...)
	}
	e.queue = append(e.queue, mfOutput{data, key})
	return true, nil
}

func (e *mfEncoder) Close() {
	if e.t == nil {
		return
	}
	_ = e.t.do(func() error {
		if e.tf != 0 {
			comCall(e.tf, tfProcessMessage, mftMsgEndStreaming, 0)
		}
		e.release()
		if e.act != 0 {
			comCall(e.act, activateShutdownObject)
			comRelease(e.act)
			e.act = 0
		}
		return nil
	})
	e.t.stop()
	e.t = nil
}
