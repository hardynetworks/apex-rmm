//go:build linux && (amd64 || arm64) && !nodlopen

package desktop

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// Hardware H.264 encoding on Linux through VA-API (libva), which covers Intel (iHD / i965
// drivers) and AMD (Mesa radeonsi) GPUs. libva is loaded at run time, so computers without it
// just keep using OpenH264. NVIDIA's Linux driver has no VA-API encoder; those use OpenH264.
//
// We write the SPS and PPS ourselves (with BT.709 colour information and "no reordering", which
// lets browsers show each frame as soon as it's decoded) and let the driver write the slices from
// the same parameters. Only I and P frames, one reference frame, POC type 2.
//
// Struct offsets are for libva 1.x (VA-API 1.0+, stable ABI) on 64-bit targets, taken with
// offsetof() from the libva 2.20 headers.

const (
	vaSuccess = 0

	vaProfileH264ConstrainedBaseline = 13
	vaProfileH264Main                = 6
	vaProfileH264High                = 7
	vaEntrypointEncSlice             = 6
	vaEntrypointEncSliceLP           = 8

	vaConfigAttribRTFormat      = 0
	vaConfigAttribRateControl   = 5
	vaConfigAttribPackedHeaders = 10
	vaAttribNotSupported        = 0x80000000
	vaRTFormatYUV420            = 1
	vaRCCBR                     = 2
	vaRCVBR                     = 4
	vaPackedSequence            = 1
	vaPackedPicture             = 2

	vaFourccNV12          = 0x3231564e
	vaSurfaceAttribFormat = 1
	vaSurfaceAttribSet    = 2
	vaGenericInteger      = 1
	vaProgressive         = 1
	vaInvalidID           = 0xffffffff

	vaCodedBuffer        = 21
	vaSeqParamBuffer     = 22
	vaPicParamBuffer     = 23
	vaSliceParamBuffer   = 24
	vaPackedParamBuffer  = 25
	vaPackedDataBuffer   = 26
	vaMiscParamBuffer    = 27
	vaMiscFrameRate      = 0
	vaMiscRateControl    = 1
	vaMiscHRD            = 5
	vaPictureInvalid     = 1
	vaPictureShortTermRf = 8

	// struct sizes / offsets
	vaPicSize       = 36 // VAPictureH264
	vaSeqSize       = 1132
	vaPicParamSize  = 648
	vaSliceSize     = 3140
	vaImageSize     = 120
	vaImageFmtSize  = 48
	vaImageBufOff   = 52
	vaImagePitches  = 68
	vaImageOffsets  = 80
	vaSegSize       = 48
	vaSegBufOff     = 16
	vaSegNextOff    = 24
	vaSurfAttrSize  = 24
	vaRCSize        = 60
	vaFrameRateSize = 24
	vaHRDSize       = 24
	vaPackedHdrSize = 28
)

type vaLib struct {
	getDisplayDRM, initialize, terminate, queryVendor, maxEntrypoints, queryEntrypoints,
	getConfigAttribs, createConfig, destroyConfig, createSurfaces, destroySurfaces,
	createContext, destroyContext, createBuffer, destroyBuffer, mapBuffer, unmapBuffer,
	beginPicture, renderPicture, endPicture, syncSurface, deriveImage, createImage,
	destroyImage, putImage uintptr
}

var (
	vaOnce   sync.Once
	vaLoaded *vaLib
	vaErr    error
)

func loadVA() (*vaLib, error) {
	vaOnce.Do(func() {
		va, err := dlOpen("libva.so.2")
		if err != nil {
			vaErr = errors.New("VA-API (libva) isn't installed")
			return
		}
		drm, err := dlOpen("libva-drm.so.2")
		if err != nil {
			vaErr = errors.New("VA-API DRM support (libva-drm) isn't installed")
			return
		}
		l := &vaLib{}
		for _, s := range []struct {
			lib  uintptr
			name string
			fn   *uintptr
		}{
			{drm, "vaGetDisplayDRM", &l.getDisplayDRM}, {va, "vaInitialize", &l.initialize}, {va, "vaTerminate", &l.terminate},
			{va, "vaQueryVendorString", &l.queryVendor}, {va, "vaMaxNumEntrypoints", &l.maxEntrypoints},
			{va, "vaQueryConfigEntrypoints", &l.queryEntrypoints}, {va, "vaGetConfigAttributes", &l.getConfigAttribs},
			{va, "vaCreateConfig", &l.createConfig}, {va, "vaDestroyConfig", &l.destroyConfig},
			{va, "vaCreateSurfaces", &l.createSurfaces}, {va, "vaDestroySurfaces", &l.destroySurfaces},
			{va, "vaCreateContext", &l.createContext}, {va, "vaDestroyContext", &l.destroyContext},
			{va, "vaCreateBuffer", &l.createBuffer}, {va, "vaDestroyBuffer", &l.destroyBuffer},
			{va, "vaMapBuffer", &l.mapBuffer}, {va, "vaUnmapBuffer", &l.unmapBuffer},
			{va, "vaBeginPicture", &l.beginPicture}, {va, "vaRenderPicture", &l.renderPicture}, {va, "vaEndPicture", &l.endPicture},
			{va, "vaSyncSurface", &l.syncSurface}, {va, "vaDeriveImage", &l.deriveImage}, {va, "vaCreateImage", &l.createImage},
			{va, "vaDestroyImage", &l.destroyImage}, {va, "vaPutImage", &l.putImage},
		} {
			if *s.fn, err = dlSym(s.lib, s.name); err != nil {
				vaErr = fmt.Errorf("libva: %s missing", s.name)
				return
			}
		}
		vaLoaded = l
	})
	return vaLoaded, vaErr
}

func vaCall(fn uintptr, args ...uintptr) int32 { return int32(dlCall(fn, args...)) }

func cString(p uintptr) string {
	if p == 0 {
		return ""
	}
	var b []byte
	for i := uintptr(0); i < 256; i++ {
		c := *(*byte)(ptrFrom(p + i))
		if c == 0 {
			break
		}
		b = append(b, c)
	}
	return string(b)
}

// vaOut holds out-parameters and argument arrays on the heap.
type vaOut struct {
	major, minor int32
	n            int32
	eps          [64]int32
	attrs        [3][2]uint32 // VAConfigAttrib {type, value}
	cfg, ctx     uint32
	surf         [3]uint32
	sattr        [vaSurfAttrSize]byte
	buf          uint32
	bufs         [16]uint32
	ptr          uintptr
	img          [vaImageSize]byte
	fmt          [vaImageFmtSize]byte
}

// vaDevice is an initialised VA display on one render node with an H.264 encode entrypoint.
type vaDevice struct {
	l       *vaLib
	fd      int
	dpy     uintptr
	node    string
	vendor  string
	profile int32
	entry   int32
	o       *vaOut
}

func (d *vaDevice) close() {
	if d.dpy != 0 {
		vaCall(d.l.terminate, d.dpy)
	}
	if d.fd >= 0 {
		syscall.Close(d.fd)
	}
}

func renderNodes() []string {
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	sort.Strings(nodes)
	return nodes
}

// openVADevice finds the first render node whose driver can encode H.264.
func openVADevice() (*vaDevice, error) {
	l, err := loadVA()
	if err != nil {
		return nil, err
	}
	nodes := renderNodes()
	if len(nodes) == 0 {
		return nil, errors.New("no GPU render node (/dev/dri/renderD*)")
	}
	var errs []string
	for _, node := range nodes {
		d, err := tryVADevice(l, node)
		if err == nil {
			return d, nil
		}
		errs = append(errs, node+": "+err.Error())
	}
	return nil, errors.New(strings.Join(errs, "; "))
}

func tryVADevice(l *vaLib, node string) (*vaDevice, error) {
	fd, err := syscall.Open(node, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	d := &vaDevice{l: l, fd: fd, node: node, o: new(vaOut)}
	d.dpy = dlCall(l.getDisplayDRM, uintptr(fd))
	if d.dpy == 0 {
		d.close()
		return nil, errors.New("vaGetDisplayDRM failed")
	}
	if st := vaCall(l.initialize, d.dpy, uintptr(unsafe.Pointer(&d.o.major)), uintptr(unsafe.Pointer(&d.o.minor))); st != vaSuccess {
		d.dpy = 0
		d.close()
		return nil, fmt.Errorf("vaInitialize failed (%d): no VA-API driver for this GPU?", st)
	}
	d.vendor = cString(dlCall(l.queryVendor, d.dpy))
	if n := vaCall(l.maxEntrypoints, d.dpy); n <= 0 || n > int32(len(d.o.eps)) {
		d.close()
		return nil, errors.New("unexpected entrypoint count")
	}
	for _, p := range []int32{vaProfileH264ConstrainedBaseline, vaProfileH264Main, vaProfileH264High} {
		d.o.n = 0
		if vaCall(l.queryEntrypoints, d.dpy, uintptr(p), uintptr(unsafe.Pointer(&d.o.eps[0])), uintptr(unsafe.Pointer(&d.o.n))) != vaSuccess {
			continue
		}
		for _, want := range []int32{vaEntrypointEncSlice, vaEntrypointEncSliceLP} {
			for _, ep := range d.o.eps[:d.o.n] {
				if ep == want {
					d.profile, d.entry = p, ep
					return d, nil
				}
			}
		}
	}
	d.close()
	return nil, fmt.Errorf("%s can't encode H.264", d.vendor)
}

func vaLabel(vendor string) string {
	v := vendor
	if i := strings.Index(v, " - "); i > 0 { // "Intel iHD driver for Intel(R) Gen Graphics - 24.1.0 ()"
		v = v[:i]
	}
	if len(v) > 70 {
		v = v[:70]
	}
	return "VA-API: " + v
}

func probeHWEncoder() (string, error) {
	d, err := openVADevice()
	if err != nil {
		return "", err
	}
	defer d.close()
	return vaLabel(d.vendor), nil
}

type vaEncoder struct {
	*vaDevice
	w, h, aw, ah int // picture and macroblock-aligned surface size
	params       h264Params
	packed       uint32 // packed headers the driver takes from us
	cfg, ctx     uint32
	src          uint32
	recon        [2]uint32
	coded        uint32
	codedSize    int
	derive       bool   // map the surface directly (else upload with vaPutImage)
	imgID        uint32 // upload image when not deriving
	imgBuf       uint32
	pitch        [2]uint32
	offset       [2]uint32
	bitrate      int
	fps          float64
	frameNum     int
	frames       int // since the last IDR
	idrID        int
	cur          int
	started      bool
	forceKey     bool
	rateChanged  bool
	nv12         []byte
	hdr          []byte // SPS + PPS
}

func newHWEncoder(w, h, bitrate int, fps float64) (VideoEncoder, error) {
	if w < 64 || h < 64 {
		return nil, errors.New("picture too small for the hardware encoder")
	}
	d, err := openVADevice()
	if err != nil {
		return nil, err
	}
	e := &vaEncoder{vaDevice: d, w: w, h: h, aw: (w + 15) &^ 15, ah: (h + 15) &^ 15, bitrate: bitrate, fps: fps,
		cfg: vaInvalidID, ctx: vaInvalidID, coded: vaInvalidID, imgID: vaInvalidID, src: vaInvalidID}
	if err := e.open(); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (e *vaEncoder) open() error {
	l, o := e.l, e.o
	o.attrs = [3][2]uint32{{vaConfigAttribRTFormat, 0}, {vaConfigAttribRateControl, 0}, {vaConfigAttribPackedHeaders, 0}}
	if st := vaCall(l.getConfigAttribs, e.dpy, uintptr(e.profile), uintptr(e.entry), uintptr(unsafe.Pointer(&o.attrs[0])), 3); st != vaSuccess {
		return fmt.Errorf("vaGetConfigAttributes failed (%d)", st)
	}
	if o.attrs[0][1]&vaRTFormatYUV420 == 0 {
		return errors.New("the encoder doesn't take YUV 4:2:0")
	}
	rc := uint32(vaRCCBR)
	if o.attrs[1][1]&vaRCCBR == 0 {
		if o.attrs[1][1]&vaRCVBR == 0 {
			return errors.New("the encoder has no bitrate control")
		}
		rc = vaRCVBR
	}
	if o.attrs[2][1] != vaAttribNotSupported {
		e.packed = o.attrs[2][1] & (vaPackedSequence | vaPackedPicture)
	}
	o.attrs[0][1] = vaRTFormatYUV420
	o.attrs[1][1] = rc
	o.attrs[2][1] = e.packed
	n := 3
	if e.packed == 0 {
		n = 2
	}
	if st := vaCall(l.createConfig, e.dpy, uintptr(e.profile), uintptr(e.entry), uintptr(unsafe.Pointer(&o.attrs[0])), uintptr(n), uintptr(unsafe.Pointer(&o.cfg))); st != vaSuccess {
		return fmt.Errorf("vaCreateConfig failed (%d)", st)
	}
	e.cfg = o.cfg

	clear(o.sattr[:])
	le := binary.LittleEndian
	le.PutUint32(o.sattr[0:], vaSurfaceAttribFormat)
	le.PutUint32(o.sattr[4:], vaSurfaceAttribSet)
	le.PutUint32(o.sattr[8:], vaGenericInteger)
	le.PutUint32(o.sattr[16:], vaFourccNV12)
	if st := vaCall(l.createSurfaces, e.dpy, vaRTFormatYUV420, uintptr(e.aw), uintptr(e.ah), uintptr(unsafe.Pointer(&o.surf[0])), 3, uintptr(unsafe.Pointer(&o.sattr[0])), 1); st != vaSuccess {
		return fmt.Errorf("vaCreateSurfaces %dx%d failed (%d)", e.aw, e.ah, st)
	}
	e.src, e.recon = o.surf[0], [2]uint32{o.surf[1], o.surf[2]}
	if st := vaCall(l.createContext, e.dpy, uintptr(e.cfg), uintptr(e.aw), uintptr(e.ah), vaProgressive, uintptr(unsafe.Pointer(&o.surf[0])), 3, uintptr(unsafe.Pointer(&o.ctx))); st != vaSuccess {
		return fmt.Errorf("vaCreateContext failed (%d)", st)
	}
	e.ctx = o.ctx
	e.codedSize = e.aw*e.ah*3/2 + 64<<10
	if st := vaCall(l.createBuffer, e.dpy, uintptr(e.ctx), vaCodedBuffer, uintptr(e.codedSize), 1, 0, uintptr(unsafe.Pointer(&o.buf))); st != vaSuccess {
		return fmt.Errorf("coded buffer: vaCreateBuffer failed (%d)", st)
	}
	e.coded = o.buf

	// Uploads: map the surface itself when the driver allows it, else go through an image.
	if vaCall(l.deriveImage, e.dpy, uintptr(e.src), uintptr(unsafe.Pointer(&o.img[0]))) == vaSuccess {
		ok := le.Uint32(o.img[4:]) == vaFourccNV12
		vaCall(l.destroyImage, e.dpy, uintptr(le.Uint32(o.img[0:])))
		e.derive = ok
	}
	if !e.derive {
		clear(o.fmt[:])
		le.PutUint32(o.fmt[0:], vaFourccNV12)
		le.PutUint32(o.fmt[4:], 1) // VA_LSB_FIRST
		le.PutUint32(o.fmt[8:], 12)
		if st := vaCall(l.createImage, e.dpy, uintptr(unsafe.Pointer(&o.fmt[0])), uintptr(e.w), uintptr(e.h), uintptr(unsafe.Pointer(&o.img[0]))); st != vaSuccess {
			return fmt.Errorf("vaCreateImage failed (%d)", st)
		}
		e.imgID, e.imgBuf = le.Uint32(o.img[0:]), le.Uint32(o.img[vaImageBufOff:])
		e.pitch = [2]uint32{le.Uint32(o.img[vaImagePitches:]), le.Uint32(o.img[vaImagePitches+4:])}
		e.offset = [2]uint32{le.Uint32(o.img[vaImageOffsets:]), le.Uint32(o.img[vaImageOffsets+4:])}
	}

	mbW, mbH := e.aw/16, e.ah/16
	e.params = h264Params{
		profile: map[int32]int{vaProfileH264ConstrainedBaseline: 66, vaProfileH264Main: 77, vaProfileH264High: 100}[e.profile],
		level:   h264Level(mbW*mbH, e.fps), mbW: mbW, mbH: mbH, cropR: (e.aw - e.w) / 2, cropB: (e.ah - e.h) / 2,
		log2MaxFrameN: 8, cabac: e.profile != vaProfileH264ConstrainedBaseline, picInitQP: 26, maxRefFrames: 1, deblockControl: true,
	}
	e.hdr = append(e.params.sps(), e.params.pps()...)
	e.nv12 = make([]byte, e.w*e.h*3/2)
	return nil
}

func (e *vaEncoder) Size() (int, int) { return e.w, e.h }
func (e *vaEncoder) Name() string     { return vaLabel(e.vendor) + " (hardware)" }
func (e *vaEncoder) Hardware() bool   { return true }
func (e *vaEncoder) ForceKeyframe()   { e.forceKey = true }

func (e *vaEncoder) SetRate(bitrate int, fps float64) {
	if d := bitrate - e.bitrate; d > e.bitrate/20 || -d > e.bitrate/20 {
		e.bitrate = bitrate
		e.rateChanged = true
	}
	if fps != e.fps {
		e.fps = fps
		e.rateChanged = true
	}
}

// upload copies the frame into the source surface as NV12.
func (e *vaEncoder) upload(f *Frame) error {
	l, o, le := e.l, e.o, binary.LittleEndian
	bgraToNV12(f, e.nv12[:e.w*e.h], e.nv12[e.w*e.h:], e.w, e.h, e.w)
	imgID, imgBuf, pitch, offset := e.imgID, e.imgBuf, e.pitch, e.offset
	if e.derive {
		if st := vaCall(l.deriveImage, e.dpy, uintptr(e.src), uintptr(unsafe.Pointer(&o.img[0]))); st != vaSuccess {
			return fmt.Errorf("vaDeriveImage failed (%d)", st)
		}
		imgID, imgBuf = le.Uint32(o.img[0:]), le.Uint32(o.img[vaImageBufOff:])
		pitch = [2]uint32{le.Uint32(o.img[vaImagePitches:]), le.Uint32(o.img[vaImagePitches+4:])}
		offset = [2]uint32{le.Uint32(o.img[vaImageOffsets:]), le.Uint32(o.img[vaImageOffsets+4:])}
		defer vaCall(l.destroyImage, e.dpy, uintptr(imgID))
	}
	o.ptr = 0
	if st := vaCall(l.mapBuffer, e.dpy, uintptr(imgBuf), uintptr(unsafe.Pointer(&o.ptr))); st != vaSuccess || o.ptr == 0 {
		return fmt.Errorf("vaMapBuffer (image) failed (%d)", st)
	}
	// Row by row, in order: the mapping may be uncached GPU memory, where only sequential
	// writes are fast.
	for y := 0; y < e.h; y++ {
		dst := unsafe.Slice((*byte)(ptrFrom(o.ptr+uintptr(offset[0])+uintptr(y)*uintptr(pitch[0]))), e.w)
		copy(dst, e.nv12[y*e.w:])
	}
	uv := e.nv12[e.w*e.h:]
	for y := 0; y < e.h/2; y++ {
		dst := unsafe.Slice((*byte)(ptrFrom(o.ptr+uintptr(offset[1])+uintptr(y)*uintptr(pitch[1]))), e.w)
		copy(dst, uv[y*e.w:])
	}
	vaCall(l.unmapBuffer, e.dpy, uintptr(imgBuf))
	if !e.derive {
		if st := vaCall(l.putImage, e.dpy, uintptr(e.src), uintptr(e.imgID), 0, 0, uintptr(e.w), uintptr(e.h), 0, 0, uintptr(e.w), uintptr(e.h)); st != vaSuccess {
			return fmt.Errorf("vaPutImage failed (%d)", st)
		}
	}
	return nil
}

// buffer creates a parameter buffer holding data and queues it for this picture.
func (e *vaEncoder) buffer(typ int, data []byte, list *[]uint32) error {
	o := e.o
	if st := vaCall(e.l.createBuffer, e.dpy, uintptr(e.ctx), uintptr(typ), uintptr(len(data)), 1, uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(&o.buf))); st != vaSuccess {
		return fmt.Errorf("vaCreateBuffer type %d failed (%d)", typ, st)
	}
	*list = append(*list, o.buf)
	return nil
}

func vaPicture(b []byte, id uint32, frameIdx, poc int, flags uint32) {
	le := binary.LittleEndian
	le.PutUint32(b[0:], id)
	le.PutUint32(b[4:], uint32(frameIdx))
	le.PutUint32(b[8:], flags)
	le.PutUint32(b[12:], uint32(int32(poc)))
	le.PutUint32(b[16:], uint32(int32(poc)))
}

func vaInvalidPictures(b []byte, n int) {
	for i := 0; i < n; i++ {
		vaPicture(b[i*vaPicSize:], vaInvalidID, 0, 0, vaPictureInvalid)
	}
}

func (e *vaEncoder) Encode(f *Frame, tsMillis int64) ([]byte, bool, error) {
	if err := e.upload(f); err != nil {
		return nil, false, err
	}
	le := binary.LittleEndian
	key := !e.started || e.forceKey
	if key {
		e.frameNum, e.frames = 0, 0
		if e.started {
			e.idrID = (e.idrID + 1) & 0xffff
		}
	}
	var list []uint32
	defer func() {
		for _, b := range list {
			vaCall(e.l.destroyBuffer, e.dpy, uintptr(b))
		}
	}()
	fps := max(1, int(e.fps+0.5))
	if key {
		seq := make([]byte, vaSeqSize)
		seq[1] = byte(e.params.level)
		le.PutUint32(seq[4:], uint32(fps*60)) // intra_period: informational (we choose frame types)
		le.PutUint32(seq[8:], uint32(fps*60))
		le.PutUint32(seq[12:], 1) // ip_period: no B-frames
		le.PutUint32(seq[16:], uint32(e.bitrate))
		le.PutUint32(seq[20:], uint32(e.params.maxRefFrames))
		le.PutUint16(seq[24:], uint16(e.params.mbW))
		le.PutUint16(seq[26:], uint16(e.params.mbH))
		// chroma 4:2:0 | frame_mbs_only | direct_8x8 | log2_max_frame_num-4 | poc type 2
		le.PutUint32(seq[28:], 1|0x4|0x20|uint32(e.params.log2MaxFrameN-4)<<6|2<<10)
		if e.params.cropR > 0 || e.params.cropB > 0 {
			seq[1068] = 1
			le.PutUint32(seq[1076:], uint32(e.params.cropR))
			le.PutUint32(seq[1084:], uint32(e.params.cropB))
		}
		le.PutUint32(seq[1108:], 1)             // num_units_in_tick
		le.PutUint32(seq[1112:], uint32(2*fps)) // time_scale
		if err := e.buffer(vaSeqParamBuffer, seq, &list); err != nil {
			return nil, false, err
		}
		if e.packed&vaPackedSequence != 0 {
			if err := e.packedHeader(1, e.params.sps(), &list); err != nil {
				return nil, false, err
			}
		}
		if e.packed&vaPackedPicture != 0 {
			if err := e.packedHeader(2, e.params.pps(), &list); err != nil {
				return nil, false, err
			}
		}
	}
	if key || e.rateChanged {
		if err := e.rateBuffers(e.started && !key, &list); err != nil {
			return nil, false, err
		}
		e.rateChanged = false
	}

	poc := 2 * e.frames
	cur, ref := e.recon[e.cur], e.recon[1-e.cur]
	pic := make([]byte, vaPicParamSize)
	vaPicture(pic[0:], cur, e.frameNum, poc, 0)
	vaInvalidPictures(pic[36:], 16)
	if !key {
		vaPicture(pic[36:], ref, (e.frameNum-1)&(1<<e.params.log2MaxFrameN-1), poc-2, vaPictureShortTermRf)
	}
	le.PutUint32(pic[612:], e.coded)
	le.PutUint16(pic[620:], uint16(e.frameNum))
	pic[622] = byte(e.params.picInitQP)
	flags := uint32(0x2 | 0x200) // reference_pic_flag | deblocking_filter_control_present
	if key {
		flags |= 1
	}
	if e.params.cabac {
		flags |= 0x8
	}
	le.PutUint32(pic[628:], flags)
	if err := e.buffer(vaPicParamBuffer, pic, &list); err != nil {
		return nil, false, err
	}

	sl := make([]byte, vaSliceSize)
	le.PutUint32(sl[4:], uint32(e.params.mbW*e.params.mbH))
	le.PutUint32(sl[8:], vaInvalidID)
	if key {
		sl[12] = 2 // I
	} else {
		sl[12] = 0 // P
	}
	le.PutUint16(sl[14:], uint16(e.idrID))
	vaInvalidPictures(sl[36:], 32)
	vaInvalidPictures(sl[1188:], 32)
	if !key {
		vaPicture(sl[36:], ref, (e.frameNum-1)&(1<<e.params.log2MaxFrameN-1), poc-2, vaPictureShortTermRf)
	}
	if err := e.buffer(vaSliceParamBuffer, sl, &list); err != nil {
		return nil, false, err
	}

	l := e.l
	if st := vaCall(l.beginPicture, e.dpy, uintptr(e.ctx), uintptr(e.src)); st != vaSuccess {
		return nil, false, fmt.Errorf("vaBeginPicture failed (%d)", st)
	}
	copy(e.o.bufs[:], list)
	if st := vaCall(l.renderPicture, e.dpy, uintptr(e.ctx), uintptr(unsafe.Pointer(&e.o.bufs[0])), uintptr(len(list))); st != vaSuccess {
		vaCall(l.endPicture, e.dpy, uintptr(e.ctx))
		return nil, false, fmt.Errorf("vaRenderPicture failed (%d)", st)
	}
	if st := vaCall(l.endPicture, e.dpy, uintptr(e.ctx)); st != vaSuccess {
		return nil, false, fmt.Errorf("vaEndPicture failed (%d)", st)
	}
	if st := vaCall(l.syncSurface, e.dpy, uintptr(e.src)); st != vaSuccess {
		return nil, false, fmt.Errorf("vaSyncSurface failed (%d)", st)
	}
	out, err := e.readCoded()
	if err != nil {
		return nil, false, err
	}
	if !isAnnexB(out) {
		return nil, false, errors.New("the hardware encoder's output isn't an H.264 byte stream")
	}
	if key && nalTypes(out)&(1<<nalSPS) == 0 {
		out = append(append([]byte(nil), e.hdr...), out...)
	}
	e.started, e.forceKey = true, false
	e.cur ^= 1
	e.frames++
	e.frameNum = (e.frameNum + 1) & (1<<e.params.log2MaxFrameN - 1)
	return out, key, nil
}

func (e *vaEncoder) packedHeader(typ uint32, data []byte, list *[]uint32) error {
	p := make([]byte, vaPackedHdrSize)
	binary.LittleEndian.PutUint32(p[0:], typ)
	binary.LittleEndian.PutUint32(p[4:], uint32(len(data)*8))
	p[8] = 1 // has_emulation_bytes
	if err := e.buffer(vaPackedParamBuffer, p, list); err != nil {
		return err
	}
	return e.buffer(vaPackedDataBuffer, data, list)
}

// rateBuffers sends the bitrate, frame rate and buffer size (reset: a change mid-stream).
func (e *vaEncoder) rateBuffers(reset bool, list *[]uint32) error {
	le := binary.LittleEndian
	rc := make([]byte, 4+vaRCSize)
	le.PutUint32(rc[0:], vaMiscRateControl)
	le.PutUint32(rc[4:], uint32(e.bitrate))
	le.PutUint32(rc[8:], 100)  // target_percentage: CBR
	le.PutUint32(rc[12:], 500) // window_size ms: react quickly
	if reset {
		le.PutUint32(rc[28:], 1)
	}
	if err := e.buffer(vaMiscParamBuffer, rc, list); err != nil {
		return err
	}
	fr := make([]byte, 4+vaFrameRateSize)
	le.PutUint32(fr[0:], vaMiscFrameRate)
	le.PutUint32(fr[4:], uint32(max(1, int(e.fps+0.5)))) // denominator 0 = 1
	if err := e.buffer(vaMiscParamBuffer, fr, list); err != nil {
		return err
	}
	hrd := make([]byte, 4+vaHRDSize)
	le.PutUint32(hrd[0:], vaMiscHRD)
	le.PutUint32(hrd[4:], uint32(e.bitrate/4)) // initial fullness
	le.PutUint32(hrd[8:], uint32(e.bitrate/2)) // half a second of buffer: little queueing
	return e.buffer(vaMiscParamBuffer, hrd, list)
}

func (e *vaEncoder) readCoded() ([]byte, error) {
	o := e.o
	o.ptr = 0
	if st := vaCall(e.l.mapBuffer, e.dpy, uintptr(e.coded), uintptr(unsafe.Pointer(&o.ptr))); st != vaSuccess || o.ptr == 0 {
		return nil, fmt.Errorf("vaMapBuffer (coded) failed (%d)", st)
	}
	defer vaCall(e.l.unmapBuffer, e.dpy, uintptr(e.coded))
	var out []byte
	for seg, n := o.ptr, 0; seg != 0 && n < 64; n++ {
		size := *(*uint32)(ptrFrom(seg))
		buf := *(*uintptr)(ptrFrom(seg + vaSegBufOff))
		if size > uint32(e.codedSize) {
			return nil, errors.New("coded segment too large")
		}
		if size > 0 && buf != 0 {
			out = append(out, unsafe.Slice((*byte)(ptrFrom(buf)), size)...)
		}
		seg = *(*uintptr)(ptrFrom(seg + vaSegNextOff))
	}
	return out, nil
}

func (e *vaEncoder) Close() {
	if e.vaDevice == nil {
		return
	}
	l := e.l
	if e.dpy != 0 {
		if e.coded != vaInvalidID {
			vaCall(l.destroyBuffer, e.dpy, uintptr(e.coded))
		}
		if e.imgID != vaInvalidID {
			vaCall(l.destroyImage, e.dpy, uintptr(e.imgID))
		}
		if e.ctx != vaInvalidID {
			vaCall(l.destroyContext, e.dpy, uintptr(e.ctx))
		}
		if e.src != vaInvalidID {
			e.o.surf = [3]uint32{e.src, e.recon[0], e.recon[1]}
			vaCall(l.destroySurfaces, e.dpy, uintptr(unsafe.Pointer(&e.o.surf[0])), 3)
		}
		if e.cfg != vaInvalidID {
			vaCall(l.destroyConfig, e.dpy, uintptr(e.cfg))
		}
	}
	e.vaDevice.close()
	e.vaDevice = nil
}
