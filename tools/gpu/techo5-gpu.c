// SPDX-License-Identifier: MIT
//
// techo5-gpu: the GPU for echod on the mainline 2nd gen Show 8 (Mali-G72) and 2nd gen Show 5
// (Mali-T720), and on the 1st gen Show 5's vendor kernel (Mali-T720 behind Arm's kbase driver), through
// Mesa's panfrost. One process owns the GPU and the panel, and echod asks it, over a SOCK_SEQPACKET
// socket on fd 3, for two things:
//
//   - the screen: echod draws its landscape canvas into shared memory as it always has; this uploads
//     it, draws it rotated onto the portrait panel, and shows it with a page flip at vblank (DRM/KMS
//     through GBM, so no tearing and no rotation on the cores). A video frame is drawn the same way,
//     with the canvas's controls blended over it. Where the kernel has no DRM (the 1st gen Show 5's)
//     the panel is the framebuffer device instead: see "the framebuffer's panel" below.
//   - the camera: a packed 10-bit Bayer frame is unpacked, demosaiced (bilinear, edges mirrored) and
//     put through echod's tone tables in a fragment shader, and read back as RGBA, or as YUYV for the
//     Show 8's JPEG encoder.
//
// The shaders are OpenGL ES 2.0, the most the Show 5's Mali-T720 offers. Should this process be
// missing or die, echod draws and develops on the cores as it did before.
//
// Messages are struct req one way and struct rep the other; buffers are memfds passed once, with
// SCM_RIGHTS, and mapped on both sides.

#define _GNU_SOURCE
#include <EGL/egl.h>
#include <EGL/eglext.h>
#include <GLES2/gl2.h>
#include <GLES2/gl2ext.h>
#include <errno.h>
#include <fcntl.h>
#include <gbm.h>
#include <linux/fb.h>
#include <poll.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <math.h>
#include <time.h>
#include <unistd.h>
#include <xf86drm.h>
#include <xf86drmMode.h>
#if defined(__aarch64__) || defined(__ARM_NEON)
#include <arm_neon.h>
#endif

enum {
	OP_HELLO = 1,
	OP_DISPLAY_OPEN = 2,	// a[0..2] canvas w, h, rotated; fd: the canvas (w*h*4)
	OP_PRESENT = 3,		// draw the canvas; a[0] bit 0: measure it first, the reply's a[0] then being its
				// brightest red, green or blue value plus 1; bit 1 (without bit 0): answer as soon
				// as the canvas has been copied, which frees echod to draw the next frame while
				// this one is drawn and waits for the panel. The request after it waits for the
				// frame to be on the panel, and is answered with the frame's error in its own
				// place if there was one. Only the framebuffer's panel answers early; elsewhere
				// the bit changes nothing.
	OP_PRESENT_FRAME = 4,	// a[0..1] frame w, h in panel orientation, a[2..5] overlay rect in canvas
				// coordinates (x0, y0, x1, y1), a[6] bit 0: the frame's bytes are B, G, R, A (the
				// framebuffer's order), else R, G, B, A; fd: the frame (w*h*4), passed when it changes
	OP_DEVELOP = 5,		// a[0..4] w, h, bpl, blue first, out; fds: raw, tables (3*2048 bytes), out,
				// passed when they change. out: 0 RGBA (w*h*4) and 1 YUYV (w*h*2) read back into
				// the out buffer; 3 YUV 4:2:0 planes (Y, Cb, Cr: w*h*3/2) read back likewise; 2
				// YUYV left in a linear buffer of the GPU's whose dmabuf the reply carries the
				// first time (a[0] 1 when it does, a[1] its stride), for a JPEG encoder to read in
				// place: on these SoCs the CPU reads GPU memory uncached, about 160 MB/s, so a
				// picture read back costs more than developing it.
	OP_BLANK = 6,		// a[0]: 1 off, 0 on
	OP_COLOR = 8,		// the display pipeline's own color blocks (CCORR and GAMMA, as the CRTC's CTM and
				// GAMMA_LUT): a[0] bit 0 a matrix is given, else the identity; bit 1 curves are given,
				// else none (the identity, should a curve have been set before); fd: struct color,
				// passed when it changes. The reply's a[0] is GAMMA_LUT_SIZE, a[1] bit 0 there is a
				// CTM, bit 1 a GAMMA_LUT. a[0] 0 with no CTM or LUT ever set costs nothing. On the
				// framebuffer's panel there are no such blocks: the matrix is applied where the
				// panel's pixels are drawn (and says so as a CTM), and there are no curves.
	OP_SYNC = 10,		// nothing of its own: answered once a frame presented early is on the panel
	// Effects: frames drawn through a fragment shader of echod's own, over the canvas (see "effects").
	OP_FX_PROGRAM = 11,	// a[0] the program's slot, a[1] 0: a present's, 1: a pass's (OP_FX_PASS), 2:
				// items' (OP_FX_ITEMS); fd: its source, text. The reply's text is the compiler's
				// when it is refused (-EINVAL).
	OP_FX_TEXTURE = 12,	// a[0] a texture's slot, a[1..2] its w, h, a[3] bit 0: read smoothly between its
				// texels, a[4..5] the rows changed, from and to (0, 0: all); fd: its pixels
				// (w*h*4, bytes R, G, B, A), passed when the buffer is new. Copied now.
	OP_FX_PRESENT = 13,	// draw the canvas through a program: a[0] bit 0: the canvas is as it was last
				// copied (no new copy), bit 1: answer early, as OP_PRESENT's; a[1] the program's
				// slot, a[2] how many of its parameters (vec4s) are given, a[3] the texture slots
				// it reads, a bit each; a[4] if not 0, draw the frame again every a[4] ms, its
				// passes too, for up to a[5] ms or until the next request (an effect that moves by
				// itself: its programs' `since`); fd: the parameters (floats), passed when the
				// buffer is new
	OP_FX_PASS = 14,	// draw a pass's program into a texture now, for a present's program to read: a[0]
				// the program's slot, a[1] the texture's (one OP_FX_TEXTURE made, not among those
				// read), a[2] how many parameters, a[3] the textures it reads, as OP_FX_PRESENT's;
				// a[4], a[5] the rectangle drawn, x0 | y0 << 16 and x1 | y1 << 16 (0, 0: all of
				// it); fd: the parameters, the same buffer as OP_FX_PRESENT's, taken now
	OP_FX_ITEMS = 15,	// items for the next present to draw over its frame, each a quad of their own
				// program's: a[0] the program's slot, a[1] how many items, a[2] how many
				// parameters, a[3] the textures it reads; a[4] which of FX_ITEMSETS buffers holds
				// them; a[5] bit 0: fd[0] is the items (12 floats each), bit 1: the next fd is the
				// parameters' buffer. The items are copied now.
	OP_LIFT = 9,		// the gain every present from now draws its pixels with, for a backlight turned down
				// by as much (echod's screen/lift.go): a[0] the gain in 1/65536, 0 or 65536 and
				// under being none; a[1] bit 0: draw the last canvas again with it now, which is
				// -EAGAIN when the last present was not the canvas alone.
	// A hardware-decoded video frame in MM21 (MediaTek 16x32 tiles, Y then NV12 UV), detiled, converted to
	// RGB, cropped, scaled and turned onto the panel by the GPU (see "MM21").
	OP_PRESENT_MM21 = 16,	// a[0] buf w | buf h << 16 (the buffer's, tile-aligned: w % 16, h % 32 == 0),
				// plus in bits 30-31 of a[0]: bit 30 the matrix is BT.709 (else BT.601), bit 31 full
				// range (else limited); a[1] crop x | y << 16, plus bit 31: nearest (else bilinear);
				// a[2] crop w | h << 16; a[3] destination x0 | y0 << 16 and a[4] x1 | y1 << 16, in
				// canvas coordinates (outside it the frame is black); a[5], a[6] the overlay's
				// rectangle as x0 | y0 << 16 and x1 | y1 << 16, as OP_PRESENT_FRAME's a[2..5] (empty:
				// none); fd: the frame, buf w * buf h * 3 / 2 bytes, passed when it changes
	OP_PRESENT_NV12 = 18,	// the same from a frame the CPU already de-tiled: linear NV12, w * h * 3 / 2 bytes (Y,
				// then Cb, Cr interleaved at w * h), a[0] w | h << 16 and the flag bits as op 16's; the
				// crop is inside it (the whole of it, usually); w, h even. Sampled with the GPU's own
				// filtering (a[1] bit 31: nearest, else linear), so it costs a fraction of op 16.
	OP_NV12_CHECK = 19,	// OP_MM21_CHECK for a linear NV12 frame
	OP_MM21_CHECK = 17,	// the same, drawn at the crop's size, 1:1, into a buffer and read back, for
				// comparing with a CPU conversion: a[0..2] as OP_PRESENT_MM21's without the flag
				// bits, a[3] the flags (bit 0 BT.709, bit 1 full range; always nearest); fds: the
				// frame (as OP_PRESENT_MM21's, when new), the out buffer (crop w * h * 4 bytes, R,
				// G, B, A), when new
	OP_CAPS = 20,		// negotiated GPU/backend capabilities and driver quirk parameters: versioned
				// struct gpu_caps in reply.text, byte length in reply.a[0]
	OP_FX_ALLOC = 21,	// allocate/resize GPU render-target texture without memfd/zero-upload:
				// a[0] slot, a[1..2] w, h, a[3] bit 0 linear, bit 1 clear transparent
	OP_FX_ABORT = 22,	// cancel queued FX passes & item sets cleanly without presenting
	OP_FX_FRAME = 23,	// atomic FX frame submission (base + all item sets + optional canvas band)
				// in a single shared memfd (struct fx_frame_wire); a[0] serial, a[1] bytes
	OP_VIDEO_SLOT = 24,	// register/unregister persistent shared video buffer slot: a[0] slot (0..15),
				// a[1] size, a[2] gen, a[3] bit 0 unregister, bit 1 dmabuf; fd when registering
	OP_PRESENT_VIDEO_SLOT = 25, // present registered video slot (zero CPU copy, generation checked)
	OP_METRICS = 26,	// helper-side telemetry (struct gpu_metrics in reply.text, len in reply.a[0])
	OP_POST_FILTER = 27,	// GPU post-process affine color filter (e.g. E-ink paper-and-ink ramp):
				// a[0] bit 0 = enable (with struct post_filter in shm fd), 0 = disable;
				// latched for subsequent presents without triggering an immediate redraw.
};

enum {
	CAP_PRESENTS_AHEAD  = 1u << 0,
	CAP_HIGHP_FRAG      = 1u << 1,
	CAP_SAFE_SELF_TIME  = 1u << 2,
	CAP_FX_LIFT_COLOR   = 1u << 3,
	CAP_DITHERED_ITEMS  = 1u << 4,
	CAP_ROWS_ONLY_TEX   = 1u << 5,
	CAP_VIDEO_SKIP_OVER = 1u << 6,
	CAP_ITEMS_TO_TEX    = 1u << 7,
	CAP_PRECOMPILE_VAR  = 1u << 8,
	CAP_FX_ALLOC        = 1u << 9,
	CAP_FX_ABORT        = 1u << 10,
	CAP_FX_FRAME        = 1u << 11,
	CAP_VIDEO_SLOTS     = 1u << 12,
	CAP_DMABUF_VIDEO    = 1u << 13,
	CAP_CANVAS_BANDS    = 1u << 14,
	CAP_STRUCT_ERR      = 1u << 15,
	CAP_ASYNC_DRM       = 1u << 16,
	CAP_CAMERA_GL       = 1u << 17,
	CAP_METRICS         = 1u << 18,
	CAP_POST_FILTER     = 1u << 19,
};

enum {
	SCANOUT_UNKNOWN             = 0,
	SCANOUT_DRM_GBM             = 1,
	SCANOUT_FBDEV_IMPORT        = 2,
	SCANOUT_FBDEV_READBACK      = 3,
	SCANOUT_FBDEV_READBACK_SWAP = 4,
	SCANOUT_FB_TEST             = 5,
};

enum {
	ERR_CLASS_NONE    = 0,
	ERR_CLASS_PROTO   = 1,
	ERR_CLASS_SHADER  = 2,
	ERR_CLASS_GL      = 3,
	ERR_CLASS_DEVICE  = 4,
	ERR_CLASS_SCANOUT = 5,
	ERR_MAGIC         = 0x54354552u, // "T5ER"
};

struct gpu_caps {
	// ABI v1 prefix (48 bytes):
	uint32_t abi_version;
	uint32_t flags;
	uint32_t reply_wait_ms;
	uint32_t max_tex_size;
	uint32_t max_tex_units;
	uint32_t max_frag_uniforms;
	uint32_t max_programs;
	uint32_t max_textures;
	uint32_t max_itemsets;
	uint32_t refresh_hz;
	uint32_t partial_upload_pct;
	uint32_t preferred_tile_h;
	// ABI v2 extensions (bytes 48..72):
	uint32_t nv12_stride_align;
	uint32_t scanout_kind;
	uint32_t video_slots;
	uint32_t caps_flags2;
	uint32_t safety_wait_floor_ms;
	uint32_t gl_major_minor;
};

struct gpu_metrics {
	uint64_t flip_count;
	uint64_t flip_seq;
	uint64_t last_flip_ns;
	uint64_t self_redraws;
	uint64_t upload_bytes;
	uint64_t gl_est_bytes;
	uint32_t present_us_p50;
	uint32_t present_us_p95;
	uint32_t present_us_p99;
	uint32_t flip_interval_us;
	uint32_t drm_timeouts;
	uint32_t fx_errors;
};

_Static_assert(sizeof(struct gpu_caps) <= 112, "gpu_caps must fit in rep.text");
_Static_assert(sizeof(struct gpu_metrics) <= 112, "gpu_metrics must fit in rep.text");

enum {
	FX_TEX_LINEAR    = 1u << 0,
	FX_TEX_ROWS_ONLY = 1u << 1,
	FX_ALLOC_LINEAR  = 1u << 0,
	FX_ALLOC_CLEAR   = 1u << 1,
	FX_PASS_ONESHOT  = 1u << 30,
	FX_PASS_ITEMS    = 1u << 31,
	FX_PASS_N_MASK   = 0x3fffffffu,
	FX_FRAME_MAGIC       = 0x54354646u, // "T5FF"
	FX_FRAME_SKIP_CANVAS = 1u << 0,
	FX_FRAME_AHEAD       = 1u << 1,
	FX_FRAME_CANVAS_BAND = 1u << 2,
	FX_FRAME_SET_UPLOAD  = 1u << 0,
	VIDEO_SLOTS          = 16,
	VIDEO_SLOT_UNREG     = 1u << 0,
	VIDEO_SLOT_DMABUF    = 1u << 1,
};

// struct color is OP_COLOR's buffer: a 3x3 matrix applied to the panel's R, G, B (row-major, out =
// m * in, 16.16 fixed point), then one curve a channel, 256 points over the input's range, 0..65535.
struct color {
	int32_t m[9];
	uint16_t curve[3][256];
};

// struct post_filter is OP_POST_FILTER's buffer: an affine transform applied to the panel's R, G, B
// (row-major 3x3 matrix + 3-element offset, 16.16 fixed point: out = m * in + off * alpha).
struct post_filter {
	int32_t m[9];
	int32_t off[3];
};

struct req {
	uint32_t op;
	uint32_t a[7];
};

struct rep {
	int32_t status;		// 0, or a negative errno
	uint32_t a[3];
	char text[112];
};

static const char *log_name = "techo5-gpu";
static int debug; // TECHO5_GPU_DEBUG set: time each development's steps on stderr

static double now_ms(void)
{
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return t.tv_sec * 1e3 + t.tv_nsec / 1e6;
}
#define say(...) do { fprintf(stderr, "%s: ", log_name); fprintf(stderr, __VA_ARGS__); fputc('\n', stderr); } while (0)

// ---- shared buffers ----

// MAX_SIDE caps every picture's width and height (and a raw frame's bytes a line at twice it), so the
// sizes worked out from a request, done in 64 bits, stay far from overflowing anything.
#define MAX_SIDE 8192

struct shm {
	int fd;
	void *p;
	size_t size;
};

// shm_take puts the memfd *fd, when one was passed, in m's place, and takes it: *fd becomes -1, and
// it is closed here if it cannot be used. Either way m must then hold need bytes. Nothing of m changes
// unless the new buffer is mapped and big enough: a request refused leaves what was there.
static void shm_drop(struct shm *m)
{
	if (m->p)
		munmap(m->p, m->size);
	if (m->fd >= 0)
		close(m->fd);
	m->p = NULL;
	m->size = 0;
	m->fd = -1;
}

static int shm_take(struct shm *m, int *fd, uint64_t need)
{
	if (*fd < 0)
		return m->p && m->size >= need ? 0 : -EINVAL;
	int f = *fd;
	*fd = -1;
	off_t size = lseek(f, 0, SEEK_END);
	if (size <= 0 || (uint64_t)size < need || (uint64_t)size > SIZE_MAX) {
		close(f);
		return -EINVAL;
	}
	void *p = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_SHARED, f, 0);
	if (p == MAP_FAILED) {
		int err = -errno;
		close(f);
		return err;
	}
	if (m->p)
		munmap(m->p, m->size);
	if (m->fd >= 0)
		close(m->fd);
	m->fd = f, m->p = p, m->size = size;
	return 0;
}

// side_ok is whether a width or height is one a request may ask for.
static int side_ok(uint32_t v) { return v > 0 && v <= MAX_SIDE; }

// ---- GL ----

// gl_log is what the compiler last said against a shader, for a reply to carry.
static char gl_log[1024];

static GLuint shader(GLenum type, const char *src)
{
	GLuint s = glCreateShader(type);
	glShaderSource(s, 1, &src, NULL);
	glCompileShader(s);
	GLint ok;
	glGetShaderiv(s, GL_COMPILE_STATUS, &ok);
	if (!ok) {
		glGetShaderInfoLog(s, sizeof(gl_log), NULL, gl_log);
		say("shader: %s", gl_log);
		glDeleteShader(s);
		return 0;
	}
	return s;
}

// program links vs and fs, both with defines ("#define ..." lines, or "") ahead of them so
// precision/feature defines such as NO_HIGHP stay matched across vertex and fragment stages.
static GLuint program(const char *vs, const char *defines, const char *fs)
{
	char *vsrc = malloc(strlen(defines) + strlen(vs) + 1);
	char *fsrc = malloc(strlen(defines) + strlen(fs) + 1);
	if (!vsrc || !fsrc) {
		free(vsrc);
		free(fsrc);
		return 0;
	}
	strcpy(vsrc, defines);
	strcat(vsrc, vs);
	strcpy(fsrc, defines);
	strcat(fsrc, fs);
	GLuint v = shader(GL_VERTEX_SHADER, vsrc), f = shader(GL_FRAGMENT_SHADER, fsrc);
	free(vsrc);
	free(fsrc);
	if (!v || !f) {
		glDeleteShader(v); // 0 is ignored
		glDeleteShader(f);
		return 0;
	}
	GLuint p = glCreateProgram();
	glAttachShader(p, v);
	glAttachShader(p, f);
	glBindAttribLocation(p, 0, "pos");
	glLinkProgram(p);
	// The program keeps what it linked; the shaders go with it when it is deleted.
	glDeleteShader(v);
	glDeleteShader(f);
	GLint ok;
	glGetProgramiv(p, GL_LINK_STATUS, &ok);
	if (!ok) {
		glGetProgramInfoLog(p, sizeof(gl_log), NULL, gl_log);
		say("link: %s", gl_log);
		glDeleteProgram(p);
		return 0;
	}
	return p;
}

// One full-target quad. The fragment shaders work out their pixel from uv, the target's coordinates
// from 0 to 1, bottom-up, interpolated at full precision. Not from gl_FragCoord: OpenGL ES 2.0 gives it
// only medium precision, a 16-bit float on these GPUs, which cannot hold x + 0.5 past 1024, so on the
// Show 8 every odd column beyond 1024 came out as its even neighbor.
//
// flip turns uv upside down, for a target whose first row in memory is the panel's top one (the
// framebuffer's panel): the shaders below go on taking uv as a window's, bottom-up.
static const char *vs_quad =
	"attribute vec2 pos;\n"
	"uniform float flip;\n"
	"#ifdef NO_HIGHP\n"
	"varying mediump vec2 uv;\n"
	"#else\n"
	"varying highp vec2 uv;\n"
	"#endif\n"
	"void main() {\n"
	"  uv = pos * 0.5 + 0.5;\n"
	"  if (flip > 0.5) uv.y = 1.0 - uv.y;\n"
	"  gl_Position = vec4(pos, 0.0, 1.0);\n"
	"}\n";

// Tight canvas-space rectangle vertex shader (for NV12 video destination & video controls HUD):
// projects rect (x0, y0, x1, y1) directly into rotated/flipped NDC so fragment shaders never run
// outside the video or controls rectangle and need no per-pixel discard/bounds branch.
static const char *vs_rect =
	"attribute vec2 pos;\n"
	"uniform vec4 rect;\n"
	"uniform float panelw, panelh, rotated, flip;\n"
	"#ifdef NO_HIGHP\n"
	"varying mediump vec2 v_c;\n"
	"varying mediump vec2 v_pp;\n"
	"varying mediump vec2 v_uv;\n"
	"#else\n"
	"varying highp vec2 v_c;\n"
	"varying highp vec2 v_pp;\n"
	"varying highp vec2 v_uv;\n"
	"#endif\n"
	"void main() {\n"
	"  v_uv = pos;\n"
	"  vec2 c = mix(rect.xy, rect.zw, pos);\n"
	"  v_c = c;\n"
	"  vec2 pp = rotated > 0.5 ? vec2(panelw - c.y, c.x) : c;\n"
	"  v_pp = pp;\n"
	"  gl_Position = vec4(2.0 * pp.x / panelw - 1.0, flip > 0.5 ? 2.0 * pp.y / panelh - 1.0 : 1.0 - 2.0 * pp.y / panelh, 0.0, 1.0);\n"
	"}\n";

static void quad(void)
{
	static const GLfloat v[] = { -1, -1, 1, -1, -1, 1, 1, 1 };
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 0, v);
	glEnableVertexAttribArray(0);
	glDrawArrays(GL_TRIANGLE_STRIP, 0, 4);
}

static void rect_quad(void)
{
	static const GLfloat v[] = { 0, 0, 1, 0, 0, 1, 1, 1 };
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 0, v);
	glEnableVertexAttribArray(0);
	glDrawArrays(GL_TRIANGLE_STRIP, 0, 4);
}

// Rows. GL counts the window's rows from the bottom (gl_FragCoord.y), while the panel scans out from the
// top and textures hold their first uploaded row, the top one, at t = 0. So the panel row from the top
// is panelh - gl_FragCoord.y, and texture coordinates are taken in top-down picture coordinates. (The
// camera passes draw into a texture and read it back in the same row order, so they need no turn.)
//
// The lift: with the backlight turned down to 1/gain^2.2 of what was asked, every pixel is drawn gain
// times as bright, so the panel shows what it would have. Drawn to an 8-bit buffer, a plain gain would
// skip a code every 1/(gain-1) of them, a step that can show in a smooth dark gradient; an ordered dither
// (4x4 Bayer, from the panel pixel p) puts each pixel on one of its two neighboring codes instead, on
// average at the exact value. The code is taken back to its integer first: a sampler's 8-bit value is
// not exactly k/255 on every GPU (llvmpipe's is a little under), and the dither's margin is 1/32. A gain of 1 leaves the pixel exactly as it was. Nothing clips that the
// gain was chosen for (echod keeps the canvas's brightest value times the gain at 255 or under); what is
// over is held at 255.
//
// The two programs that draw the panel's pixels come in variants, picked for each frame by what it
// needs (panel_program): LIFT when the gain is over 1, TONE when a color matrix is applied here, and,
// for the canvas, OVER when it is the controls blended over a frame. A shader that tests for these as
// it runs pays for them on every pixel all the same, a GPU having no cheap branches: on the 1st gen
// Show 5's Mali-T720 the canvas took 12 ms that way and 3 ms with nothing to test.
#define LIFT_GLSL \
	"uniform float gain;\n" \
	"float bayer2(vec2 a) { return 2.0 * a.x + 3.0 * a.y - 4.0 * a.x * a.y; }\n" \
	"vec3 lift(vec3 c, vec2 p) {\n" \
	"  vec2 a = mod(floor(p), 4.0);\n" \
	"  float m = 4.0 * bayer2(mod(a, 2.0)) + bayer2(floor(a / 2.0));\n" \
	"  vec3 k = floor(c * 255.0 + 0.5);\n" \
	"  return min(floor(k * gain + (m + 0.5) / 16.0), 255.0) / 255.0;\n" \
	"}\n"

// The color matrix (OP_COLOR on fbdev) and/or affine post-filter (OP_POST_FILTER on both DRM and
// fbdev): applied to what goes to the panel, after the lift. Because an affine transform
// F(c) = ctm * c + ctm_off satisfies F(fg + bg*(1-a)) = (ctm*fg + ctm_off*a) + F(bg)*(1-a),
// premultiplied OVER blends distribute cleanly through tone_a(v, a).
#define TONE_GLSL \
	"uniform mat3 ctm;\n" \
	"uniform vec3 ctm_off;\n" \
	"vec3 tone(vec3 c) { return clamp(ctm * c + ctm_off, 0.0, 1.0); }\n" \
	"vec3 tone_a(vec3 c, float a) { return clamp(ctm * c + ctm_off * a, 0.0, 1.0); }\n"

// The canvas onto the panel: panel pixel (px, py) shows canvas (py, panelW-1-px) when rotated, as
// hardware/screen's rotate does. The canvas is premultiplied RGBA; the panel has no alpha.
// When OVER is defined, vs_rect draws only the tight controls quad (zero discard, zero out-of-rect
// fragment work). When NO_HIGHP is defined (strict ES 2.0 without fragment highp), normalized uv
// avoids >1024 mediump coordinate rounding.
static const char *fs_canvas =
	"#ifdef NO_HIGHP\n"
	"precision mediump float;\n"
	"#else\n"
	"precision highp float;\n"
	"#endif\n"
	"#ifdef OVER\n"
	"varying vec2 v_c;\n"
	"varying vec2 v_pp;\n"
	"#else\n"
	"varying vec2 uv;\n"
	"#endif\n"
	"uniform sampler2D canvas;\n"
	"uniform vec2 csize;\n"		// canvas w, h
	"uniform float panelw;\n"
	"uniform float panelh;\n"
	"uniform float rotated;\n"
	LIFT_GLSL
	TONE_GLSL
	"void main() {\n"
	"#ifdef OVER\n"
	"  vec2 p = v_pp;\n"
	"  vec4 t = texture2D(canvas, v_c / csize);\n"
	"#else\n"
	"#ifdef NO_HIGHP\n"
	"  vec2 p = vec2(uv.x * panelw, (1.0 - uv.y) * panelh);\n"
	"  vec2 tc = rotated > 0.5 ? vec2(1.0 - uv.y, 1.0 - uv.x) : vec2(uv.x, 1.0 - uv.y);\n"
	"  vec4 t = texture2D(canvas, tc);\n"
	"#else\n"
	"  vec2 p = vec2(uv.x * panelw, (1.0 - uv.y) * panelh);\n"
	"  vec2 c = rotated > 0.5 ? vec2(p.y, panelw - p.x) : p;\n"
	"  vec4 t = texture2D(canvas, c / csize);\n"
	"#endif\n"
	"#endif\n"
	"  vec3 v = t.rgb;\n"
	"#ifdef LIFT\n"
	"#ifdef OVER\n"
	"  v *= gain;\n"
	"#else\n"
	"  v = lift(v, p);\n"
	"#endif\n"
	"#endif\n"
	"#ifdef TONE\n"
	"#ifdef OVER\n"
	"  v = tone_a(v, t.a);\n"
	"#else\n"
	"  v = tone(v);\n"
	"#endif\n"
	"#endif\n"
	"#ifdef OVER\n"
	"  gl_FragColor = vec4(v, t.a);\n"
	"#else\n"
	"  gl_FragColor = vec4(v, 1.0);\n"
	"#endif\n"
	"}\n";

// A video frame, already in the panel's orientation, top row first like the canvas.
static const char *fs_frame =
	"#ifdef NO_HIGHP\n"
	"precision mediump float;\n"
	"#else\n"
	"precision highp float;\n"
	"#endif\n"
	"varying vec2 uv;\n"
	"uniform sampler2D frame;\n"
	"uniform float panelw;\n"
	"uniform float panelh;\n"
	"uniform float bgra;\n"	// 1: the frame's bytes are B, G, R, A
	LIFT_GLSL
	TONE_GLSL
	"void main() {\n"
	"  vec2 p = vec2(uv.x * panelw, (1.0 - uv.y) * panelh);\n"
	"  vec3 c = texture2D(frame, vec2(uv.x, 1.0 - uv.y)).rgb;\n"
	"  vec3 v = bgra > 0.5 ? c.bgr : c;\n"
	"#ifdef LIFT\n"
	"  v = lift(v, p);\n"
	"#endif\n"
	"#ifdef TONE\n"
	"  v = tone(v);\n"
	"#endif\n"
	"  gl_FragColor = vec4(v, 1.0);\n"
	"}\n";

// The camera, in two passes. Unpack: the raw frame is a LUMINANCE texture of its bytes, bpl wide, four
// 10-bit samples in five bytes, least significant bits first, so sample k of a group is made of bytes k
// and k+1 of it: floor(lo / 4^k) + mod(hi, 4^(k+1)) * 256 / 4^k, with no branch on k. Each sample is
// unpacked once, into an RGBA texture of the frame's size (high eight bits in r, low two in g), rather
// than by every neighbor that reads it.
static const char *fs_unpack =
	"precision highp float;\n"
	"varying highp vec2 uv;\n"
	"uniform sampler2D raw;\n"
	"uniform vec2 size;\n"		// w, h in pixels
	"uniform float bpl;\n"
	"void main() {\n"
	"  float x = floor(uv.x * size.x), y = (floor(uv.y * size.y) + 0.5) / size.y;\n"
	"  float grp = floor(x / 4.0), k = x - grp * 4.0, b = grp * 5.0 + k;\n"
	"  float lo = floor(texture2D(raw, vec2((b + 0.5) / bpl, y)).r * 255.0 + 0.5);\n"
	"  float hi = floor(texture2D(raw, vec2((b + 1.5) / bpl, y)).r * 255.0 + 0.5);\n"
	"  float p = exp2(2.0 * k);\n"
	"  float v = floor(lo / p) + mod(hi, 4.0 * p) * (256.0 / p);\n"
	"  float h8 = floor(v / 4.0);\n"
	"  gl_FragColor = vec4(h8 / 255.0, (v - h8 * 4.0) / 255.0, 0.0, 1.0);\n"
	"}\n";

// Develop: bilinear demosaic of the unpacked samples (edges mirrored, as Full does), then the tone
// tables, a 2048x3 LUMINANCE texture indexed by twice a sample (they run on the 11-bit scale of a
// summed green pair). Nine reads a pixel, and the colors picked by the pixel's place in its Bayer
// cell with arithmetic, not branches: neighboring pixels sit at all four places, and a GPU running
// them together would otherwise pay for every branch on each.
static const char *fs_develop =
	"precision highp float;\n"
	"varying highp vec2 uv;\n"
	"uniform sampler2D samples;\n"
	"uniform sampler2D tables;\n"
	"uniform vec2 size;\n"
	"uniform float bluefirst;\n"
	"float at(float x, float y) {\n"
	"  x = x < 0.0 ? 1.0 : (x >= size.x ? size.x - 2.0 : x);\n"
	"  y = y < 0.0 ? 1.0 : (y >= size.y ? size.y - 2.0 : y);\n"
	"  vec2 t = texture2D(samples, (vec2(x, y) + 0.5) / size).rg;\n"
	"  return floor(t.r * 255.0 + 0.5) * 4.0 + floor(t.g * 255.0 + 0.5);\n"
	"}\n"
	"float lut(float row, float v) { return texture2D(tables, vec2((2.0 * v + 0.5) / 2048.0, (row + 0.5) / 3.0)).r; }\n"
	"void main() {\n"
	"  float x = floor(uv.x * size.x), y = floor(uv.y * size.y);\n"
	"  float c = at(x, y);\n"
	"  float l = at(x - 1.0, y), r = at(x + 1.0, y), u = at(x, y - 1.0), d = at(x, y + 1.0);\n"
	"  float ul = at(x - 1.0, y - 1.0), ur = at(x + 1.0, y - 1.0), dl = at(x - 1.0, y + 1.0), dr = at(x + 1.0, y + 1.0);\n"
	"  float hor = floor((l + r) / 2.0), ver = floor((u + d) / 2.0);\n"
	"  float cross = floor((l + r + u + d) / 4.0), diag = floor((ul + ur + dl + dr) / 4.0);\n"
	"  float ox = mod(x, 2.0), oy = mod(y, 2.0);\n"
	"  float s0 = (1.0 - ox) * (1.0 - oy), s1 = ox * (1.0 - oy), s2 = (1.0 - ox) * oy, s3 = ox * oy;\n"
	// red site: (c, cross, diag); green on a red row: (hor, c, ver); green on a blue row: (ver, c,
	// hor); blue site: (diag, cross, c), before any swap of red and blue.
	"  vec3 rgb = s0 * vec3(c, cross, diag) + s1 * vec3(hor, c, ver) + s2 * vec3(ver, c, hor) + s3 * vec3(diag, cross, c);\n"
	"  if (bluefirst > 0.5) rgb = rgb.bgr;\n"
	"  gl_FragColor = vec4(lut(0.0, rgb.r), lut(1.0, rgb.g), lut(2.0, rgb.b), 1.0);\n"
	"}\n";

// RGBA to YUYV: one output texel per two pixels, (Y0, Cb, Y1, Cr), BT.601 full range as JFIF has it,
// the pair's chroma their average; the bytes read back are the encoder's YUYV as they are.
static const char *fs_yuyv =
	"precision highp float;\n"
	"varying highp vec2 uv;\n"
	"uniform sampler2D rgb;\n"
	"uniform vec2 size;\n"		// the RGBA picture's w, h
	"void main() {\n"
	"  float x = floor(uv.x * size.x * 0.5) * 2.0, y = floor(uv.y * size.y) + 0.5;\n"
	"  vec3 a = texture2D(rgb, vec2((x + 0.5) / size.x, y / size.y)).rgb;\n"
	"  vec3 b = texture2D(rgb, vec2((x + 1.5) / size.x, y / size.y)).rgb;\n"
	"  float y0 = dot(a, vec3(0.299, 0.587, 0.114)), y1 = dot(b, vec3(0.299, 0.587, 0.114));\n"
	"  vec3 m = (a + b) * 0.5;\n"
	"  float cb = dot(m, vec3(-0.168736, -0.331264, 0.5)) + 128.0 / 255.0;\n"
	"  float cr = dot(m, vec3(0.5, -0.418688, -0.081312)) + 128.0 / 255.0;\n"
	"  gl_FragColor = vec4(y0, cb, y1, cr);\n"
	"}\n";

// YUV 4:2:0, one plane a pass: each output texel is four bytes of the plane, so a plane of pw x ph
// bytes is drawn pw/4 x ph and read back as it is. plane 0 is Y; 1 and 2 are Cb and Cr, each the
// average of a 2x2 block of pixels. BT.601 full range, as JFIF has it.
static const char *fs_planar =
	"precision highp float;\n"
	"varying highp vec2 uv;\n"
	"uniform sampler2D rgb;\n"
	"uniform vec2 size;\n"		// the RGBA picture's w, h
	"uniform float plane;\n"
	"vec3 px(float x, float y) { return texture2D(rgb, (vec2(x, y) + 0.5) / size).rgb; }\n"
	"float value(vec3 c) {\n"
	"  if (plane < 0.5) return dot(c, vec3(0.299, 0.587, 0.114));\n"
	"  if (plane < 1.5) return dot(c, vec3(-0.168736, -0.331264, 0.5)) + 128.0 / 255.0;\n"
	"  return dot(c, vec3(0.5, -0.418688, -0.081312)) + 128.0 / 255.0;\n"
	"}\n"
	"void main() {\n"
	"  vec4 o;\n"
	"  if (plane < 0.5) {\n"
	"    float x = floor(uv.x * size.x / 4.0) * 4.0, y = floor(uv.y * size.y);\n"
	"    o = vec4(value(px(x, y)), value(px(x + 1.0, y)), value(px(x + 2.0, y)), value(px(x + 3.0, y)));\n"
	"  } else {\n"
	"    float x = floor(uv.x * size.x / 8.0) * 8.0, y = floor(uv.y * size.y / 2.0) * 2.0;\n"
	"    vec4 v;\n"
	"    for (int i = 0; i < 4; i++) {\n"
	"      float cx = x + float(i) * 2.0;\n"
	"      v[i] = value((px(cx, y) + px(cx + 1.0, y) + px(cx, y + 1.0) + px(cx + 1.0, y + 1.0)) * 0.25);\n"
	"    }\n"
	"    o = v;\n"
	"  }\n"
	"  gl_FragColor = o;\n"
	"}\n";

// What an effect may have: programs, textures (its samplers t0 to t9) and parameters (vec4s, p[]).
#define FX_PROGRAMS 32
#define FX_TEXTURES 10
#define FX_PARAMS 32
#define FX_PASSES 4
#define FX_ITEMSETS 4
#define FX_ITEMS 4096

// Extension entry points, looked up at start: the libraries do not export them to link against.
static PFNEGLCREATEIMAGEKHRPROC create_image;
static PFNEGLDESTROYIMAGEKHRPROC destroy_image;
static PFNGLEGLIMAGETARGETTEXTURE2DOESPROC image_texture;
typedef EGLBoolean (*query_dmabuf_formats_fn)(EGLDisplay, EGLint, EGLint *, EGLint *);
static query_dmabuf_formats_fn query_dmabuf_formats;

// Cached uniform locations & active sampler info per linked FX program variant.
struct fx_locs {
	GLint u_canvas, u_csize, u_panelw, u_panelh, u_rotated, u_flip, u_gain, u_ctm, u_ctm_off, u_since, u_p;
	GLint u_tex[FX_TEXTURES];
	uint16_t sampler_mask;
	uint8_t uses_canvas;
	uint8_t max_p;
};

// Atomic OP_FX_FRAME wire format (header in shared memfd followed by inline item floats).
struct fx_frame_set_wire {
	uint32_t slot, reads, count, nparams, set_idx, flags, items_off, _pad;
	float params[FX_PARAMS * 4];
};

struct fx_frame_wire {
	uint32_t magic, serial, flags, base_slot;
	uint32_t base_nparams, base_reads, every_ms, until_ms;
	uint32_t dirty_y0, dirty_y1, num_sets, _pad;
	float base_params[FX_PARAMS * 4];
	struct fx_frame_set_wire sets[FX_ITEMSETS];
};

// Persistent shared video slot (SW NV12 memfd, HW vdec sealed memfd, or optional DMA-BUF).
struct video_slot {
	struct shm mem;
	int raw_fd;
	uint32_t size;
	uint32_t gen;
	int active;
	int is_dmabuf;
	EGLImageKHR y_img, uv_img;
	GLuint y_tex, uv_tex;
	uint32_t w, h;
};

#define PRESENT_RING 64

static struct {
	EGLDisplay dpy;
	EGLContext ctx;
	EGLConfig cfg;
	EGLSurface dummy_surf; // EGL_NO_SURFACE when surfaceless works, else 16x16 pbuffer fallback
	struct gbm_device *gbm;
	int drm;
	char gpu[64];
	struct gpu_caps caps;
	struct gpu_metrics metrics;
	uint32_t present_ring[PRESENT_RING];
	uint32_t present_ring_n, present_ring_idx;

	// Structured last-error state (populated on failures for CAP_STRUCT_ERR)
	uint32_t err_class, err_op, err_slot, err_serial;
	uint32_t def_class, def_op, def_slot, def_serial;
	uint32_t cur_op, cur_serial;
	uint32_t fx_op, later_op, later_serial;

	// screen
	int open;
	uint32_t pw, ph;	// the panel's size
	drmModeModeInfo mode;
	uint32_t conn, crtc;
	struct gbm_surface *surf;
	EGLSurface esurf;
	struct gbm_bo *shown;
	struct gbm_bo *flip_bo; // BO submitted to drmModePageFlip, awaiting flip_done
	uint64_t flip_cookie;
	double flip_submit_ms, flip_deadline_ms;
	int flip_pending;
	int flip_timed_out;
	int drm_dead;
	uint32_t flip_op, flip_serial;
	uint32_t shown_fb;
	int crtc_set;
	struct shm canvas;
	GLuint canvas_tex;
	int canvas_linear;
	uint32_t cw, ch, rotated;
	GLuint p_panel[2][8]; // the canvas's and the frame's programs, by variant (panel_program)
	struct shm frame;
	GLuint frame_tex;
	uint32_t fw, fh;
	// MM21 frames: the buffer, the textures of its Y and UV planes (as tiles, see "MM21"), the geometry
	// they were made for, the programs by variant, and the check's target
	struct shm mm, mmk, mm_out; // the present's frame, the check's own (a check must not take the present's slot), the check's out
	GLuint mm_ytex, mm_uvtex, p_mm21[8], mmc_tex, mmc_fbo;
	uint32_t mm_bw, mm_bh, mm_k, mm_th;
	// linear NV12 frames: the planes' textures, their size and filter, the programs by variant
	// (bits 0..1=V_LIFT/V_TONE, bit 3=CLAMP, bit 4=DMABUF_UV .rg swizzle)
	GLuint nv_ytex, nv_uvtex, p_nv12[32];
	uint32_t nv_w, nv_h, nv_tex_w;
	int nv_nearest;
	struct video_slot vslots[VIDEO_SLOTS];
	// the CRTC's color properties (0 when it has none), and whether either was ever set
	uint32_t ctm_prop, lut_prop, lut_size;
	int ctm_set, lut_set;
	struct shm color;
	struct shm post_filter;
	// the lift's gain (OP_LIFT), and whether the last present was the canvas alone or an FX frame,
	// so OP_LIFT and OP_COLOR can redraw what is currently on the panel
	float gain;
	int canvas_shown;
	int fx_shown;

	// the framebuffer's panel, where there is no DRM: the device (-1 on DRM), its pages mapped, a
	// line's bytes, how many pages and which is on show, and whether its bytes are B, G, R, A
	int fb;
	struct fb_var_screeninfo fb_var;
	uint8_t *fb_mem;
	size_t fb_size;
	uint32_t fb_line, fb_pages, fb_page;
	int fb_bgra, fb_test;
	// the picture the panel's pixels are drawn into, and the texture and framebuffer object it is
	// to GL; page_img when the GPU draws into its memory where it is, else it is read back
	struct shm page;
	EGLImageKHR page_img;
	GLuint page_tex, page_fbo;
	// the frame as an image the GPU reads where it is (nothing is uploaded), or none
	EGLImageKHR frame_img;
	// the color matrix (OP_COLOR), column by column as GL takes it, where the shaders apply it
	float ctm[9];
	int ctm_on;
	// the GPU post-process affine filter (OP_POST_FILTER), column-major matrix + offset
	float post_m[9];
	float post_off[3];
	int post_on;
	// effective shader tone transform: composed ctm * post (fbdev) or post alone (DRM)
	float eff_ctm[9];
	float eff_off[3];
	int eff_tone_on;

	// effects: each program's source and its variants (by V_LIFT and V_TONE), the textures and their
	// pixels, the parameters' buffer, and the frame in hand: its program, its parameters as they were
	// when it was asked for, and the textures it reads
	char *fx_src[FX_PROGRAMS];
	int fx_pass[FX_PROGRAMS]; // 0=present, 1=pass, 2=items, 3=opaque items
	uint8_t fx_need_p[FX_PROGRAMS]; // per-program vec4 p[] array size (1..FX_PARAMS)
	GLuint fx_prog[FX_PROGRAMS][4];
	struct fx_locs fx_locs[FX_PROGRAMS][4];
	GLuint fx_fbo;
	struct shm fx_mem[FX_TEXTURES];
	GLuint fx_tex[FX_TEXTURES];
	uint32_t fx_w[FX_TEXTURES], fx_h[FX_TEXTURES];
	struct shm fx_params;
	struct shm fx_frame_mem;
	float fx_p[FX_PARAMS * 4];
	uint32_t fx_slot, fx_n, fx_reads, fx_serial;
	// the passes asked for since the last present, and the frame's own, drawn again while it moves by
	// itself: when it was asked for (`since` counts from then), how often, and until when
	struct fx_pass {
		uint32_t slot, to, n, reads, x0, y0, x1, y1;
		float p[FX_PARAMS * 4];
	} fx_asked[FX_PASSES], fx_passes[FX_PASSES];
	int fx_nasked, fx_npasses;
	// the items asked for since the last present, and the frame's own, by set; each set's vertex buffer
	struct fx_items {
		uint32_t slot, n, reads, set, count;
		float p[FX_PARAMS * 4];
	} fx_iasked[FX_ITEMSETS], fx_items[FX_ITEMSETS];
	int fx_niasked, fx_nitems;
	GLuint fx_vbo[FX_ITEMSETS];
	uint32_t fx_vbo_count[FX_ITEMSETS]; // the items each vertex buffer holds now
	uint32_t fx_vbo_cap[FX_ITEMSETS];   // allocated vertex capacity in items
	GLuint fx_ebo;                      // static 16-bit index buffer for 4-vertex quads
	float *fx_vscratch;                 // grow-only CPU expansion scratch buffer
	size_t fx_vscratch_cap;             // capacity in floats
	struct shm fx_imem[FX_ITEMSETS];
	double fx_t0, fx_every, fx_until, fx_next_ms, fx_lead_ms, fx_last_done_ms, fx_last_dur_ms;

	// camera
	GLuint p_unpack, p_develop, p_yuyv, p_planar;
	struct shm raw, tables, out;
	GLuint raw_tex, tab_tex, smp_tex, rgb_tex, yuyv_tex, smp_fbo, rgb_fbo, yuyv_fbo;
	GLuint plane_tex[3], plane_fbo[3];
	uint32_t plw, plh; // the size the plane targets were made for
	// the dmabuf YUYV target, for its size
	struct gbm_bo *dma_bo;
	EGLImageKHR dma_img;
	GLuint dma_tex, dma_fbo;
	uint32_t dma_w, dma_h;
	uint32_t dw, dh, dbpl;
} g = { .drm = -1, .dummy_surf = EGL_NO_SURFACE, .canvas.fd = -1, .frame.fd = -1, .mm.fd = -1, .mmk.fd = -1,
	.mm_out.fd = -1, .raw.fd = -1, .tables.fd = -1, .out.fd = -1, .color.fd = -1, .gain = 1, .fb = -1,
	.page.fd = -1, .fx_params.fd = -1, .fx_frame_mem.fd = -1,
	.fx_mem = { { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 } },
	.fx_imem = { { .fd = -1 }, { .fd = -1 }, { .fd = -1 }, { .fd = -1 } },
	.vslots = {
		{ .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 },
		{ .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 },
		{ .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 },
		{ .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 }, { .mem.fd = -1, .raw_fd = -1 },
	} };

static void set_err(uint32_t cls, uint32_t slot)
{
	g.err_class = cls;
	g.err_op = g.cur_op;
	g.err_slot = slot;
	g.err_serial = g.cur_serial;
	if (cls == ERR_CLASS_SHADER || cls == ERR_CLASS_GL)
		g.metrics.fx_errors++;
}

static void set_flip_err(void)
{
	g.err_class = ERR_CLASS_SCANOUT;
	g.err_op = g.flip_op ? g.flip_op : (g.cur_op ? g.cur_op : OP_PRESENT);
	g.err_slot = 0;
	g.err_serial = g.flip_serial;
	g.metrics.fx_errors++;
}

static void fill_err_reply(struct rep *out, uint32_t cls, uint32_t op, uint32_t slot, uint32_t serial)
{
	if (cls == ERR_CLASS_NONE)
		return;
	out->a[0] = ((cls & 0xffu) << 24) | ((op & 0xffu) << 16) | (slot & 0xffffu);
	out->a[1] = serial;
	out->a[2] = ERR_MAGIC;
}

static void update_gl_est_bytes(void)
{
	uint64_t total = 0;
	if (g.canvas_tex)
		total += (uint64_t)g.cw * g.ch * 4;
	for (uint32_t i = 0; i < FX_TEXTURES; i++)
		if (g.fx_tex[i])
			total += (uint64_t)g.fx_w[i] * g.fx_h[i] * 4;
	if (g.frame_tex)
		total += (uint64_t)g.fw * g.fh * 4;
	if (g.mm_ytex)
		total += (uint64_t)g.mm_bw * g.mm_bh * 3 / 2;
	if (g.nv_ytex)
		total += (uint64_t)g.nv_tex_w * g.nv_h * 3 / 2;
	if (g.fb >= 0 && g.page_tex)
		total += (uint64_t)g.pw * g.ph * 4;
	g.metrics.gl_est_bytes = total;
}

static uint64_t now_ns(void)
{
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return (uint64_t)t.tv_sec * 1000000000ULL + (uint64_t)t.tv_nsec;
}

static int cmp_u32(const void *a, const void *b)
{
	uint32_t x = *(const uint32_t *)a, y = *(const uint32_t *)b;
	return x < y ? -1 : x > y ? 1 : 0;
}

static void record_flip_metric(uint64_t flip_ns, uint32_t seq, uint32_t dur_us)
{
	if (g.metrics.last_flip_ns > 0 && flip_ns > g.metrics.last_flip_ns) {
		uint64_t diff = (flip_ns - g.metrics.last_flip_ns) / 1000ULL;
		g.metrics.flip_interval_us = diff > 0xffffffffULL ? 0xffffffffu : (uint32_t)diff;
	}
	g.metrics.last_flip_ns = flip_ns;
	g.metrics.flip_count++;
	g.metrics.flip_seq = seq ? (uint64_t)seq : g.metrics.flip_count;
	g.present_ring[g.present_ring_idx] = dur_us;
	g.present_ring_idx = (g.present_ring_idx + 1) % PRESENT_RING;
	if (g.present_ring_n < PRESENT_RING)
		g.present_ring_n++;
}

static void compute_metrics_percentiles(struct gpu_metrics *m)
{
	*m = g.metrics;
	if (g.present_ring_n == 0) {
		m->present_us_p50 = m->present_us_p95 = m->present_us_p99 = 0;
		return;
	}
	uint32_t tmp[PRESENT_RING];
	memcpy(tmp, g.present_ring, g.present_ring_n * sizeof(uint32_t));
	qsort(tmp, g.present_ring_n, sizeof(uint32_t), cmp_u32);
	uint32_t n = g.present_ring_n;
	m->present_us_p50 = tmp[(n - 1) * 50 / 100];
	m->present_us_p95 = tmp[(n - 1) * 95 / 100];
	m->present_us_p99 = tmp[(n - 1) * 99 / 100];
}

static int make_offscreen_current(void)
{
	return eglMakeCurrent(g.dpy, g.dummy_surf, g.dummy_surf, g.ctx) ? 0 : -EIO;
}

static GLuint texture(void)
{
	GLuint t;
	glGenTextures(1, &t);
	glBindTexture(GL_TEXTURE_2D, t);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_WRAP_S, GL_CLAMP_TO_EDGE);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_WRAP_T, GL_CLAMP_TO_EDGE);
	return t;
}

// The panel's DRM device: the card with a connected connector. GBM on it is Mesa's kmsro, which
// renders on panfrost and allocates buffers the display can scan out.
static int open_card(void)
{
	char path[32];
	for (int i = 0; i < 8; i++) {
		snprintf(path, sizeof(path), "/dev/dri/card%d", i);
		int fd = open(path, O_RDWR | O_CLOEXEC);
		if (fd < 0)
			continue;
		drmModeRes *res = drmModeGetResources(fd);
		int found = 0;
		for (int c = 0; res && c < res->count_connectors && !found; c++) {
			drmModeConnector *conn = drmModeGetConnector(fd, res->connectors[c]);
			if (conn && conn->connection == DRM_MODE_CONNECTED && conn->count_modes > 0)
				found = 1;
			drmModeFreeConnector(conn);
		}
		drmModeFreeResources(res);
		if (found)
			return fd;
		close(fd);
	}
	return -ENODEV;
}

// panel_program is the program that draws the canvas (frame 0) or a video frame (1) onto the panel
// for what the frame needs now: the lift, the color matrix, and over, the canvas as controls over a
// frame. Each variant is compiled the first time it is asked for; 0 when it cannot be.
enum { V_LIFT = 1, V_TONE = 2, V_OVER = 4 };

#ifndef FOURCC
#define FOURCC(a, b, c, d) ((uint32_t)(a) | (uint32_t)(b) << 8 | (uint32_t)(c) << 16 | (uint32_t)(d) << 24)
#endif

static GLuint panel_program(int frame, int over)
{
	int v = (g.gain > 1 ? V_LIFT : 0) | (g.eff_tone_on ? V_TONE : 0) | (over && !frame ? V_OVER : 0);
	if (!g.p_panel[frame][v]) {
		char defines[96];
		int no_highp = !(g.caps.flags & CAP_HIGHP_FRAG);
		snprintf(defines, sizeof(defines), "%s%s%s%s",
			 no_highp ? "#define NO_HIGHP\n" : "",
			 v & V_LIFT ? "#define LIFT\n" : "",
			 v & V_TONE ? "#define TONE\n" : "",
			 v & V_OVER ? "#define OVER\n" : "");
		const char *vs = (v & V_OVER) ? vs_rect : vs_quad;
		g.p_panel[frame][v] = program(vs, defines, frame ? fs_frame : fs_canvas);
	}
	return g.p_panel[frame][v];
}

static int fb_start(void);
static int fb_pan_wait(void);
static void clock_up(void);
static void clock_down(void);

static int has_drm_card(void)
{
	char path[32];
	for (int i = 0; i < 8; i++) {
		snprintf(path, sizeof(path), "/dev/dri/card%d", i);
		if (!access(path, F_OK))
			return 1;
	}
	return 0;
}

// Declarative GPU/driver quirk table: only un-queryable silicon/driver behaviours live here;
// everything queryable (max texture size, texture units, uniforms, highp, refresh rate, scanout
// path, DMA-BUF formats) is probed at runtime in probe_caps() and exported to Go via OP_CAPS.
struct gpu_quirk {
	const char *match; // substring of GL_RENDERER, or NULL for conservative generic default
	int need_kbase;    // 1 = only when /dev/mali0 is present, 0 = any kernel driver
	uint32_t reply_wait_ms;
	uint32_t safety_wait_floor_ms; // minimum safe timeout (e.g. 8000 on kbase 4.9)
	uint32_t partial_upload_pct;
	uint32_t preferred_tile_h;
	uint32_t nv12_stride_align;    // independent of partial_upload_pct (e.g. 64 on Panfrost/Midgard/unknown)
};

static const struct gpu_quirk gpu_quirks[] = {
	{ "Mali-T720", 1, 8000, 8000, 50, 256, 64 }, // MT8163 kbase 4.9: 8s safety floor, T720 subimage stall
	{ "Mali-T720", 0, 3000,    0, 50, 256, 64 }, // Mainline Panfrost Mali-T720 (64B linear pitch align)
	{ "Mali-G",    0, 3000,    0, 75, 512, 64 }, // Mainline Panfrost Bifrost / Valhall
	{ "Adreno",    0, 3000,    0, 75, 512, 64 }, // Freedreno / Adreno
	{ "VC4",       0, 3000,    0, 50, 256, 16 }, // VideoCore VC4 (must precede "V3D": Mesa reports "VC4 V3D 2.1")
	{ "V3D",       0, 3000,    0, 75, 512, 64 }, // VideoCore V3D
	{ "PowerVR",   0, 3000,    0, 50, 256, 64 }, // PowerVR Rogue/SGX
	{ "Vivante",   0, 3000,    0, 50, 256, 64 }, // Etnaviv / Vivante
	{ "llvmpipe",  0, 8000,    0, 100, 256, 0 }, // Mesa software GL (CI / portability tests)
	{ NULL,        0, 8000,    0, 50, 256, 64 }, // Safe conservative default for any unknown GPU
};

static uint32_t fb_refresh_hz(void)
{
	if (g.fb < 0 || g.fb_test || g.fb_var.pixclock == 0)
		return 60;
	uint64_t ht = (uint64_t)g.fb_var.xres + g.fb_var.left_margin + g.fb_var.right_margin + g.fb_var.hsync_len;
	uint64_t vt = (uint64_t)g.fb_var.yres + g.fb_var.upper_margin + g.fb_var.lower_margin + g.fb_var.vsync_len;
	if (!ht || !vt)
		return 60;
	uint64_t hz = (1000000000000ULL / (uint64_t)g.fb_var.pixclock) / (ht * vt);
	return (hz >= 24 && hz <= 240) ? (uint32_t)hz : 60;
}

static int probe_dmabuf_nv12(void)
{
	const char *eext = eglQueryString(g.dpy, EGL_EXTENSIONS);
	const char *gext = (const char *)glGetString(GL_EXTENSIONS);
	if (!eext || !gext || !create_image || !destroy_image || !image_texture)
		return 0;
	if (!strstr(eext, "EGL_EXT_image_dma_buf_import"))
		return 0;
	if (!strstr(gext, "GL_OES_EGL_image"))
		return 0;
	if (query_dmabuf_formats) {
		EGLint count = 0;
		if (query_dmabuf_formats(g.dpy, 0, NULL, &count) && count > 0 && count <= 256) {
			EGLint fmts[256];
			if (query_dmabuf_formats(g.dpy, count, fmts, &count)) {
				int has_r8 = 0, has_gr88 = 0;
				for (EGLint i = 0; i < count; i++) {
					if ((uint32_t)fmts[i] == FOURCC('R', '8', ' ', ' '))
						has_r8 = 1;
					if ((uint32_t)fmts[i] == FOURCC('G', 'R', '8', '8'))
						has_gr88 = 1;
				}
				return has_r8 && has_gr88;
			}
		}
	}
	return 0;
}

static uint32_t parse_gl_version(void)
{
	const char *ver = (const char *)glGetString(GL_VERSION);
	unsigned maj = 2, min = 0;
	if (ver) {
		const char *p = ver;
		while (*p && (*p < '0' || *p > '9'))
			p++;
		sscanf(p, "%u.%u", &maj, &min);
	}
	return (maj << 16) | (min & 0xffffu);
}

static void probe_caps(void)
{
	int kbase = !access("/dev/mali0", F_OK);
	const struct gpu_quirk *q = &gpu_quirks[sizeof(gpu_quirks) / sizeof(gpu_quirks[0]) - 1];
	for (size_t i = 0; i < sizeof(gpu_quirks) / sizeof(gpu_quirks[0]); i++) {
		if (!gpu_quirks[i].match) {
			q = &gpu_quirks[i];
			break;
		}
		if (gpu_quirks[i].need_kbase && !kbase)
			continue;
		if (strstr(g.gpu, gpu_quirks[i].match)) {
			q = &gpu_quirks[i];
			break;
		}
	}
	GLint max_tex = 2048, max_units = 8, max_uni = 16;
	glGetIntegerv(GL_MAX_TEXTURE_SIZE, &max_tex);
	glGetIntegerv(GL_MAX_TEXTURE_IMAGE_UNITS, &max_units);
	glGetIntegerv(GL_MAX_FRAGMENT_UNIFORM_VECTORS, &max_uni);
	if (max_tex < 64)
		max_tex = 2048;
	if (max_units < 2)
		max_units = 8;
	if (max_uni < 16)
		max_uni = 16;
	const char *env_tex = getenv("TECHO5_GPU_MAX_TEX");
	if (env_tex) {
		int v = atoi(env_tex);
		if (v >= 256 && v < max_tex)
			max_tex = v;
	}
	const char *env_units = getenv("TECHO5_GPU_MAX_UNITS");
	if (env_units) {
		int v = atoi(env_units);
		if (v >= 2 && v < max_units)
			max_units = v;
	}
	const char *env_uni = getenv("TECHO5_GPU_MAX_FRAG_UNIFORMS");
	if (env_uni) {
		int v = atoi(env_uni);
		if (v >= 8 && v < max_uni)
			max_uni = v;
	}
	GLint range[2] = { 0, 0 }, prec = 0;
	glGetShaderPrecisionFormat(GL_FRAGMENT_SHADER, GL_HIGH_FLOAT, range, &prec);
	int highp = prec > 0 || range[0] > 0 || range[1] > 0;
	const char *env_no_highp = getenv("TECHO5_GPU_NO_HIGHP");
	if (env_no_highp && atoi(env_no_highp) != 0)
		highp = 0;
	uint32_t nv12_align = q->nv12_stride_align;
	const char *env_align = getenv("TECHO5_GPU_NV12_ALIGN");
	if (env_align) {
		int v = atoi(env_align);
		if (v >= 0 && v <= 256 && (v == 0 || (v & (v - 1)) == 0))
			nv12_align = (uint32_t)v;
	}
	uint32_t safety_floor = q->safety_wait_floor_ms;
	if (kbase && safety_floor < 8000)
		safety_floor = 8000;
	uint32_t reply_ms = q->reply_wait_ms;
	if (reply_ms < safety_floor)
		reply_ms = safety_floor;
	uint32_t flags = CAP_SAFE_SELF_TIME | CAP_FX_LIFT_COLOR | CAP_DITHERED_ITEMS |
			 CAP_ROWS_ONLY_TEX | CAP_VIDEO_SKIP_OVER | CAP_ITEMS_TO_TEX | CAP_PRECOMPILE_VAR |
			 CAP_FX_ALLOC | CAP_FX_ABORT | CAP_FX_FRAME | CAP_VIDEO_SLOTS |
			 CAP_CANVAS_BANDS | CAP_STRUCT_ERR | CAP_METRICS | CAP_POST_FILTER;
	if (g.fb >= 0)
		flags |= CAP_PRESENTS_AHEAD;
	else
		flags |= CAP_ASYNC_DRM;
	if (highp)
		flags |= CAP_HIGHP_FRAG;
	if (probe_dmabuf_nv12())
		flags |= CAP_DMABUF_VIDEO;
	uint32_t scanout = g.fb < 0 ? SCANOUT_DRM_GBM : (g.fb_test ? SCANOUT_FB_TEST : SCANOUT_FBDEV_READBACK);
	g.caps = (struct gpu_caps){
		.abi_version        = 2,
		.flags              = flags,
		.reply_wait_ms      = reply_ms,
		.max_tex_size       = (uint32_t)max_tex,
		.max_tex_units      = (uint32_t)max_units,
		.max_frag_uniforms  = (uint32_t)max_uni,
		.max_programs       = FX_PROGRAMS,
		.max_textures       = FX_TEXTURES,
		.max_itemsets       = FX_ITEMSETS,
		.refresh_hz         = g.fb >= 0 ? fb_refresh_hz() : 60,
		.partial_upload_pct = q->partial_upload_pct,
		.preferred_tile_h   = q->preferred_tile_h,
		.nv12_stride_align  = nv12_align,
		.scanout_kind       = scanout,
		.video_slots        = VIDEO_SLOTS,
		.caps_flags2        = 0,
		.safety_wait_floor_ms = safety_floor,
		.gl_major_minor     = parse_gl_version(),
	};
}

static int gl_start(void)
{
	PFNEGLGETPLATFORMDISPLAYEXTPROC get = (void *)eglGetProcAddress("eglGetPlatformDisplayEXT");
	// A test's framebuffer is the panel wherever this runs: on a desk too, whose own screen is not
	// to be taken.
	g.drm = getenv("TECHO5_GPU_FB_TEST") ? -ENODEV : open_card();
	if (g.drm < 0 && !getenv("TECHO5_GPU_FB_TEST") && has_drm_card()) {
		// A DRM board whose card failed to probe stays on the cores rather than hijacking DRM's
		// fbdev emulation; non-DRM fbdev boards (Mali kbase, legacy PowerVR/Vivante/Adreno) proceed.
		say("DRM card present but no connected panel; not falling back to fbdev emulation");
		return -ENODEV;
	}
	if (g.drm < 0) {
		// No DRM: the framebuffer's panel, and GL with no window system under it.
		int err = fb_start();
		if (err) {
			say("no DRM card with a panel, and no framebuffer to draw one on");
			return err;
		}
		clock_up();
		g.dpy = get ? get(EGL_PLATFORM_SURFACELESS_MESA, EGL_DEFAULT_DISPLAY, NULL) : EGL_NO_DISPLAY;
		if (g.dpy == EGL_NO_DISPLAY)
			g.dpy = eglGetDisplay(EGL_DEFAULT_DISPLAY);
	} else {
		g.gbm = gbm_create_device(g.drm);
		if (!g.gbm)
			return -ENODEV;
		g.dpy = get ? get(EGL_PLATFORM_GBM_KHR, g.gbm, NULL) : eglGetDisplay((EGLNativeDisplayType)g.gbm);
	}
	if (g.dpy == EGL_NO_DISPLAY || !eglInitialize(g.dpy, NULL, NULL))
		return -ENODEV;
	eglBindAPI(EGL_OPENGL_ES_API);
	EGLint attrs[] = { EGL_SURFACE_TYPE, g.fb >= 0 ? EGL_PBUFFER_BIT : EGL_WINDOW_BIT, EGL_RED_SIZE, 8, EGL_GREEN_SIZE, 8,
		EGL_BLUE_SIZE, 8, EGL_ALPHA_SIZE, 0, EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT, EGL_NONE };
	EGLConfig cfgs[64];
	EGLint n = 0;
	eglChooseConfig(g.dpy, attrs, cfgs, 64, &n);
	// The config whose native visual is the scanout format; with no window system, where everything
	// is drawn into textures, any will do.
	for (int i = 0; i < n; i++) {
		EGLint id;
		eglGetConfigAttrib(g.dpy, cfgs[i], EGL_NATIVE_VISUAL_ID, &id);
		if (id == GBM_FORMAT_XRGB8888 || g.fb >= 0) {
			g.cfg = cfgs[i];
			break;
		}
	}
	if (!g.cfg)
		return -ENODEV;
	EGLint cattrs[] = { EGL_CONTEXT_CLIENT_VERSION, 2, EGL_NONE };
	g.ctx = eglCreateContext(g.dpy, g.cfg, EGL_NO_CONTEXT, cattrs);
	if (g.ctx == EGL_NO_CONTEXT)
		return -ENODEV;
	g.dummy_surf = EGL_NO_SURFACE;
	if (!eglMakeCurrent(g.dpy, EGL_NO_SURFACE, EGL_NO_SURFACE, g.ctx)) {
		// Fallback for non-Mesa EGL stacks without EGL_KHR_surfaceless_context: tiny 16x16 pbuffer.
		EGLint pbuf_attrs[] = { EGL_WIDTH, 16, EGL_HEIGHT, 16, EGL_NONE };
		g.dummy_surf = eglCreatePbufferSurface(g.dpy, g.cfg, pbuf_attrs);
		if (g.dummy_surf == EGL_NO_SURFACE || !eglMakeCurrent(g.dpy, g.dummy_surf, g.dummy_surf, g.ctx))
			return -ENODEV;
	}
	create_image = (void *)eglGetProcAddress("eglCreateImageKHR");
	destroy_image = (void *)eglGetProcAddress("eglDestroyImageKHR");
	image_texture = (void *)eglGetProcAddress("glEGLImageTargetTexture2DOES");
	query_dmabuf_formats = (query_dmabuf_formats_fn)eglGetProcAddress("eglQueryDmaBufFormatsEXT");
	glPixelStorei(GL_UNPACK_ALIGNMENT, 1);
	glPixelStorei(GL_PACK_ALIGNMENT, 1);
	const char *rend = (const char *)glGetString(GL_RENDERER);
	snprintf(g.gpu, sizeof(g.gpu), "%s", rend ? rend : "unknown");
	// Probe GPU capabilities BEFORE compiling any shaders so missing fragment highp or optional
	// camera shaders never abort helper startup.
	probe_caps();
	if (!panel_program(0, 0) || !panel_program(1, 0))
		return -EINVAL;
	// Camera unpack/develop shaders require fragment highp and are decoupled from display startup.
	if (g.caps.flags & CAP_HIGHP_FRAG) {
		g.p_unpack = program(vs_quad, "", fs_unpack);
		g.p_develop = program(vs_quad, "", fs_develop);
		g.p_yuyv = program(vs_quad, "", fs_yuyv);
		g.p_planar = program(vs_quad, "", fs_planar);
		if (g.p_unpack && g.p_develop && g.p_yuyv && g.p_planar) {
			g.caps.flags |= CAP_CAMERA_GL;
		} else {
			if (g.p_unpack) glDeleteProgram(g.p_unpack);
			if (g.p_develop) glDeleteProgram(g.p_develop);
			if (g.p_yuyv) glDeleteProgram(g.p_yuyv);
			if (g.p_planar) glDeleteProgram(g.p_planar);
			g.p_unpack = g.p_develop = g.p_yuyv = g.p_planar = 0;
			say("camera shaders unavailable on this GPU; display stays enabled");
		}
	}
	// Pre-warm lift variants opportunistically (failure deferred to panel_program).
	const char *nh = !(g.caps.flags & CAP_HIGHP_FRAG) ? "#define NO_HIGHP\n" : "";
	char d1[64], d2[80];
	snprintf(d1, sizeof(d1), "%s#define LIFT\n", nh);
	snprintf(d2, sizeof(d2), "%s#define LIFT\n#define TONE\n", nh);
	g.p_panel[0][V_LIFT] = program(vs_quad, d1, fs_canvas);
	g.p_panel[0][V_LIFT | V_TONE] = program(vs_quad, d2, fs_canvas);
	return 0;
}

// ---- the screen ----

static void flip_done(int fd, unsigned int seq, unsigned int s, unsigned int us, void *data)
{
	(void)fd;
	uint64_t cookie = (uint64_t)(uintptr_t)data;
	if (!g.flip_pending || cookie != g.flip_cookie)
		return; // stale event from an earlier timed-out flip; ignore safely
	if (g.shown)
		gbm_surface_release_buffer(g.surf, g.shown);
	g.shown = g.flip_bo;
	g.flip_bo = NULL;
	g.flip_pending = 0;
	g.flip_timed_out = 0;
	g.flip_deadline_ms = 0;
	uint64_t fns = (s || us) ? (uint64_t)s * 1000000000ULL + (uint64_t)us * 1000ULL : now_ns();
	double dur_ms = now_ms() - g.flip_submit_ms;
	uint32_t dur_us = dur_ms > 0 ? (uint32_t)(dur_ms * 1000.0) : 0;
	record_flip_metric(fns, seq, dur_us);
}

static void bo_fb_destroy(struct gbm_bo *bo, void *data)
{
	(void)bo;
	uint32_t *fb = data;
	if (!fb)
		return;
	if (g.drm >= 0 && *fb)
		drmModeRmFB(g.drm, *fb);
	free(fb);
}

static uint32_t bo_fb(struct gbm_bo *bo)
{
	uint32_t *fb = gbm_bo_get_user_data(bo);
	if (fb)
		return *fb;
	fb = malloc(sizeof(*fb));
	if (!fb)
		return 0;
	uint32_t handles[4] = { gbm_bo_get_handle(bo).u32 }, pitches[4] = { gbm_bo_get_stride(bo) }, offsets[4] = { 0 };
	if (drmModeAddFB2(g.drm, gbm_bo_get_width(bo), gbm_bo_get_height(bo), GBM_FORMAT_XRGB8888,
			  handles, pitches, offsets, fb, 0)) {
		free(fb);
		return 0;
	}
	gbm_bo_set_user_data(bo, fb, bo_fb_destroy);
	return *fb;
}

static uint32_t pick_crtc(int fd, drmModeRes *res, drmModeConnector *conn)
{
	if (conn->encoder_id) {
		drmModeEncoder *enc = drmModeGetEncoder(fd, conn->encoder_id);
		if (enc) {
			uint32_t c = enc->crtc_id;
			uint32_t mask = enc->possible_crtcs;
			drmModeFreeEncoder(enc);
			if (c)
				return c;
			for (int i = 0; i < res->count_crtcs; i++)
				if (mask & (1u << i))
					return res->crtcs[i];
		}
	}
	for (int e = 0; e < conn->count_encoders; e++) {
		drmModeEncoder *enc = drmModeGetEncoder(fd, conn->encoders[e]);
		if (!enc)
			continue;
		uint32_t mask = enc->possible_crtcs;
		drmModeFreeEncoder(enc);
		for (int i = 0; i < res->count_crtcs; i++)
			if (mask & (1u << i))
				return res->crtcs[i];
	}
	return res->count_crtcs > 0 ? res->crtcs[0] : 0;
}

static void color_props(void);
static int set_color(uint32_t flags, const struct color *c);

// kms_open finds the panel's connector, CRTC and mode, and makes the window the panel is drawn in.
static int kms_open(void)
{
	drmModeRes *res = drmModeGetResources(g.drm);
	if (!res)
		return -ENODEV;
	drmModeConnector *conn = NULL;
	for (int c = 0; c < res->count_connectors; c++) {
		conn = drmModeGetConnector(g.drm, res->connectors[c]);
		if (conn && conn->connection == DRM_MODE_CONNECTED && conn->count_modes)
			break;
		drmModeFreeConnector(conn);
		conn = NULL;
	}
	if (!conn) {
		drmModeFreeResources(res);
		return -ENODEV;
	}
	uint32_t crtc = pick_crtc(g.drm, res, conn);
	if (!crtc) {
		drmModeFreeConnector(conn);
		drmModeFreeResources(res);
		return -ENODEV;
	}
	g.mode = conn->modes[0];
	for (int m = 0; m < conn->count_modes; m++)
		if (conn->modes[m].type & DRM_MODE_TYPE_PREFERRED)
			g.mode = conn->modes[m];
	g.conn = conn->connector_id;
	g.crtc = crtc;
	drmModeFreeConnector(conn);
	drmModeFreeResources(res);
	g.surf = gbm_surface_create(g.gbm, g.mode.hdisplay, g.mode.vdisplay, GBM_FORMAT_XRGB8888,
				    GBM_BO_USE_SCANOUT | GBM_BO_USE_RENDERING);
	if (!g.surf)
		return -ENOMEM;
	g.esurf = eglCreateWindowSurface(g.dpy, g.cfg, (EGLNativeWindowType)g.surf, NULL);
	if (g.esurf == EGL_NO_SURFACE) {
		gbm_surface_destroy(g.surf);
		g.surf = NULL;
		return -ENOMEM;
	}
	g.pw = g.mode.hdisplay, g.ph = g.mode.vdisplay;
	return 0;
}

static int fb_open(void);
static int panel(void);
static int target(GLuint *tex, GLuint *fbo, uint32_t w, uint32_t h);
static EGLImageKHR image_of(int fd, uint32_t w, uint32_t h, int bgra);

// Upload full canvas or a dirty row band [y0..y1) when below the partial upload crossover.
// Returns 0 on verified GL_NO_ERROR, or -EIO with ERR_CLASS_GL so callers never acknowledge or
// cache a stale canvas texture after a failed upload.
static int canvas_take_rows(uint32_t y0, uint32_t y1)
{
	if (g.fb_test) {
		const char *fail = getenv("TECHO5_GPU_TEST_FAIL_CANVAS");
		if (fail && fail[0] && fail[0] != '0') {
			set_err(ERR_CLASS_GL, 0);
			return -EIO;
		}
	}
	while (glGetError() != GL_NO_ERROR)
		;
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.canvas_tex);
	uint32_t pct = g.caps.partial_upload_pct ? g.caps.partial_upload_pct : 50;
	uint64_t bytes;
	if (y1 > y0 && y1 <= g.ch && (y1 - y0) * 100 < g.ch * pct) {
		uint32_t rows = y1 - y0;
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, y0, g.cw, rows, GL_RGBA, GL_UNSIGNED_BYTE,
				(const uint8_t *)g.canvas.p + (size_t)y0 * g.cw * 4);
		bytes = (uint64_t)g.cw * rows * 4;
	} else {
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, g.cw, g.ch, GL_RGBA, GL_UNSIGNED_BYTE, g.canvas.p);
		bytes = (uint64_t)g.cw * g.ch * 4;
	}
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, 0);
		return -EIO;
	}
	g.metrics.upload_bytes += bytes;
	return 0;
}

static int canvas_take(void)
{
	return canvas_take_rows(0, 0);
}

static void canvas_set_filter(int linear)
{
	if (g.canvas_linear == linear)
		return;
	GLint f = linear ? GL_LINEAR : GL_NEAREST;
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.canvas_tex);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, f);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, f);
	g.canvas_linear = linear;
}

static int display_open(struct req *r, int *fd, struct rep *out)
{
	uint32_t w = r->a[0], h = r->a[1];
	if (!side_ok(w) || !side_ok(h)) {
		set_err(ERR_CLASS_PROTO, 0);
		return -EINVAL;
	}
	int err = shm_take(&g.canvas, fd, (uint64_t)w * h * 4);
	if (err) {
		set_err(ERR_CLASS_PROTO, 0);
		return err;
	}
	if (!g.open) {
		if ((err = g.fb >= 0 ? fb_open() : kms_open())) {
			set_err(ERR_CLASS_SCANOUT, 0);
			return err;
		}
		g.canvas_tex = texture();
		g.canvas_linear = 0;
		g.open = 1;
		if (g.fb < 0) {
			color_props();
			if (g.ctm_set || g.lut_set)
				set_color(0, NULL);
		}
	}
	g.cw = w, g.ch = h, g.rotated = r->a[2] & 1;
	if ((err = panel())) {
		set_err(ERR_CLASS_DEVICE, 0);
		return err;
	}
	if (g.fb >= 0 && !g.fb_test) {
		fb_pan_wait();
		// echod may have shown pages of its own since this last did.
		struct fb_var_screeninfo v;
		if (!ioctl(g.fb, FBIOGET_VSCREENINFO, &v))
			g.fb_page = v.yoffset / g.ph < g.fb_pages ? v.yoffset / g.ph : 0;
	}
	while (glGetError() != GL_NO_ERROR)
		;
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.canvas_tex);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, g.cw, g.ch, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, 0);
		return -EIO;
	}
	g.canvas_linear = 0;
	g.canvas_shown = 0;
	g.fx_shown = 0;
	g.fx_nasked = 0;
	g.fx_niasked = 0;
	uint32_t hz = g.fb >= 0 ? fb_refresh_hz() : (g.mode.vrefresh ? g.mode.vrefresh : 60);
	g.caps.refresh_hz = hz;
	update_gl_est_bytes();
	out->a[0] = g.pw, out->a[1] = g.ph, out->a[2] = hz;
	return 0;
}

// vblank_running is whether the CRTC's vblank counter moves: three frames' time and more at 60 Hz.
// A driver without the sequence ioctl is taken at its word.
static int vblank_running(void)
{
	uint64_t a, b, ns;
	if (drmCrtcGetSequence(g.drm, g.crtc, &a, &ns))
		return 1;
	usleep(60000);
	if (drmCrtcGetSequence(g.drm, g.crtc, &b, &ns))
		return 1;
	return b != a;
}

// drm_wait_flip drains any in-flight page flip up to its original submission deadline (or
// timeout_ms when none is set), retrying EINTR. Ownership is strictly preserved: on timeout both
// g.shown and g.flip_bo remain held until completion or process teardown, and timeout is latched
// once so repeated checks never extend the stuck flip or busy-spin.
static int drm_wait_flip(int timeout_ms)
{
	if (g.drm < 0 || !g.flip_pending)
		return 0;
	double deadline = g.flip_deadline_ms > 0 ? g.flip_deadline_ms : now_ms() + timeout_ms;
	drmEventContext ev = { .version = 2, .page_flip_handler = flip_done };
	while (g.flip_pending) {
		double left = deadline - now_ms();
		if (left <= 0) {
			if (!g.flip_timed_out) {
				g.flip_timed_out = 1;
				g.metrics.drm_timeouts++;
			}
			set_flip_err();
			return -ETIMEDOUT;
		}
		struct pollfd p = { .fd = g.drm, .events = POLLIN };
		int r = poll(&p, 1, (int)(left + 0.999));
		if (r < 0) {
			if (errno == EINTR)
				continue;
			set_flip_err();
			return -errno;
		}
		if (r == 0) {
			if (!g.flip_timed_out) {
				g.flip_timed_out = 1;
				g.metrics.drm_timeouts++;
			}
			set_flip_err();
			return -ETIMEDOUT;
		}
		if (p.revents & (POLLERR | POLLHUP | POLLNVAL)) {
			g.drm_dead = 1;
			g.flip_timed_out = 1;
			set_flip_err();
			return -EIO;
		}
		if (drmHandleEvent(g.drm, &ev) != 0) {
			int e = errno ? -errno : -EIO;
			if (e == -EINTR || e == -EAGAIN)
				continue;
			g.drm_dead = 1;
			g.flip_timed_out = 1;
			set_flip_err();
			return e;
		}
	}
	return 0;
}

static int fb_show(void);

// show_ex swaps the drawn buffer onto the panel. On DRM, at most one flip is ever in-flight: any
// prior flip completes before locking the next front BO, BO ownership only transitions on
// confirmed completion, and rejected flips immediately release the new BO while keeping g.shown.
// Asynchronous return is used ONLY when sync_wait == 0 and a spare GBM buffer is free; synchronous
// requests (non-ahead presents, lift redraws, video, handoffs) always wait for scanout completion.
static int show_ex(int sync_wait)
{
	if (g.fb >= 0) {
		int err = fb_show();
		if (sync_wait) {
			int werr = fb_pan_wait();
			if (!err)
				err = werr;
		}
		return err;
	}
	int err = drm_wait_flip(200);
	if (err)
		return err;
	double t0 = now_ms();
	if (!eglSwapBuffers(g.dpy, g.esurf)) {
		set_err(ERR_CLASS_DEVICE, 0);
		return -EIO;
	}
	struct gbm_bo *bo = gbm_surface_lock_front_buffer(g.surf);
	if (!bo) {
		set_err(ERR_CLASS_SCANOUT, 0);
		return -EIO;
	}
	uint32_t fb = bo_fb(bo);
	if (!fb) {
		gbm_surface_release_buffer(g.surf, bo);
		set_err(ERR_CLASS_SCANOUT, 0);
		return -EIO;
	}
	if (!g.crtc_set) {
		err = drmModeSetCrtc(g.drm, g.crtc, fb, 0, 0, &g.conn, 1, &g.mode) ? -errno : 0;
		if (err) {
			gbm_surface_release_buffer(g.surf, bo);
			set_err(ERR_CLASS_SCANOUT, 0);
			return err;
		}
		if (!vblank_running())
			say("no vblank after the first modeset: the display pipeline has not started");
		if (g.shown)
			gbm_surface_release_buffer(g.surf, g.shown);
		g.shown = bo;
		g.crtc_set = 1;
		record_flip_metric(now_ns(), 0, (uint32_t)((now_ms() - t0) * 1000.0));
		return 0;
	}
	g.flip_cookie++;
	if (drmModePageFlip(g.drm, g.crtc, fb, DRM_MODE_PAGE_FLIP_EVENT, (void *)(uintptr_t)g.flip_cookie)) {
		err = -errno;
		gbm_surface_release_buffer(g.surf, bo);
		set_err(ERR_CLASS_SCANOUT, 0);
		return err;
	}
	g.flip_bo = bo;
	g.flip_pending = 1;
	g.flip_timed_out = 0;
	g.flip_submit_ms = t0;
	g.flip_deadline_ms = t0 + 200.0;
	g.flip_op = g.cur_op;
	g.flip_serial = g.cur_serial;
	if (sync_wait || !gbm_surface_has_free_buffers(g.surf))
		return drm_wait_flip(200);
	return 0;
}

static int show(void)
{
	return show_ex(1);
}

// panel makes the panel's pixels what is drawn on next: the window on DRM, else the page's picture.
static int panel(void)
{
	if (g.fb >= 0) {
		if (make_offscreen_current())
			return -EIO;
		glBindFramebuffer(GL_FRAMEBUFFER, g.page_fbo);
	} else {
		if (!eglMakeCurrent(g.dpy, g.esurf, g.esurf, g.ctx))
			return -EIO;
		glBindFramebuffer(GL_FRAMEBUFFER, 0);
	}
	glViewport(0, 0, g.pw, g.ph);
	glDisable(GL_BLEND);
	return 0;
}

static void eff_tone_offset(float out[3])
{
	float s = g.gain > 1.0f ? g.gain : 1.0f;
	for (int i = 0; i < 3; i++) {
		float v = g.eff_off[i] * s;
		out[i] = v > 1.0f ? 1.0f : (v < 0.0f ? 0.0f : v);
	}
}

// panel_uniforms gives prog, one of the two that draw the panel's pixels, what both take.
// A variant has only the uniforms it uses; the others' locations are -1, which GL ignores.
static void panel_uniforms(GLuint prog)
{
	float off[3];
	eff_tone_offset(off);
	glUniform1f(glGetUniformLocation(prog, "panelw"), g.pw);
	glUniform1f(glGetUniformLocation(prog, "panelh"), g.ph);
	glUniform1f(glGetUniformLocation(prog, "gain"), g.gain);
	glUniform1f(glGetUniformLocation(prog, "flip"), g.fb >= 0);
	glUniformMatrix3fv(glGetUniformLocation(prog, "ctm"), 1, GL_FALSE, g.eff_ctm);
	glUniform3fv(glGetUniformLocation(prog, "ctm_off"), 1, off);
}

// draw_canvas draws the canvas onto the panel: all of it, or, with over, only its tight rectangle
// x0, y0 to x1, y1 via vs_rect (zero discard, zero out-of-rect fragment work).
static int draw_canvas(int over, float x0, float y0, float x1, float y1)
{
	GLuint prog = panel_program(0, over);
	if (!prog) {
		set_err(ERR_CLASS_SHADER, 0);
		return 0;
	}
	glUseProgram(prog);
	canvas_set_filter(0);
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.canvas_tex);
	glUniform1i(glGetUniformLocation(prog, "canvas"), 0);
	glUniform2f(glGetUniformLocation(prog, "csize"), g.cw, g.ch);
	glUniform1f(glGetUniformLocation(prog, "rotated"), g.rotated);
	panel_uniforms(prog);
	if (over) {
		glUniform4f(glGetUniformLocation(prog, "rect"), x0, y0, x1, y1);
		rect_quad();
	} else {
		quad();
	}
	return 1;
}

// brightest is the highest red, green or blue value of n RGBA pixels: what the lift may raise to 255.
// 0.6 ms for the Show 8's 1280x800 canvas and about 0.9 ms for the Show 5's 960x480, read at about
// the memory's speed; only while the lift is on.
static unsigned brightest(const uint8_t *p, size_t n)
{
	size_t i = 0, bytes = n * 4;
	unsigned top = 0;
#if defined(__aarch64__) || defined(__ARM_NEON)
	static const uint8_t rgb[16] = { 255, 255, 255, 0, 255, 255, 255, 0, 255, 255, 255, 0, 255, 255, 255, 0 };
	uint8x16_t m0 = vdupq_n_u8(0), m1 = m0, m2 = m0, m3 = m0;
	for (; i + 64 <= bytes; i += 64) {
		m0 = vmaxq_u8(m0, vld1q_u8(p + i));
		m1 = vmaxq_u8(m1, vld1q_u8(p + i + 16));
		m2 = vmaxq_u8(m2, vld1q_u8(p + i + 32));
		m3 = vmaxq_u8(m3, vld1q_u8(p + i + 48));
	}
	m0 = vandq_u8(vmaxq_u8(vmaxq_u8(m0, m1), vmaxq_u8(m2, m3)), vld1q_u8(rgb));
#if defined(__aarch64__)
	top = vmaxvq_u8(m0);
#else
	uint8_t each[16]; // 32-bit NEON has no maximum across a vector
	vst1q_u8(each, m0);
	for (int k = 0; k < 16; k++)
		if (each[k] > top)
			top = each[k];
#endif
#endif
	for (; i < bytes; i++)
		if (i % 4 != 3 && p[i] > top)
			top = p[i];
	return top;
}

// later is what a request already answered still has to do (an early present's drawing), run before
// the next request is read.
static int (*later)(void);

// redraw_ex draws the canvas last presented again, from its texture, with the gain as it is now.
static int redraw_ex(int sync_wait)
{
	if (!g.open || !g.canvas_shown)
		return -EAGAIN;
	if (panel())
		return -EIO;
	if (!draw_canvas(0, 0, 0, g.cw, g.ch))
		return -EINVAL;
	return show_ex(sync_wait);
}

static int redraw(void)
{
	return redraw_ex(1);
}

static int redraw_later(void)
{
	return redraw_ex(0);
}

static int fx_again_ex(int sync_wait);

static int lift(struct req *r)
{
	uint32_t q = r->a[0];
	if (q > 4 * 65536)
		return -EINVAL;
	g.gain = q > 65536 ? q / 65536.0f : 1.0f;
	if (!(r->a[1] & 1))
		return 0;
	if (g.canvas_shown)
		return redraw();
	if (g.fx_shown && !g.fx_nasked && !g.fx_niasked)
		return fx_again_ex(1); // synchronous scanout before backlight update
	return -EAGAIN;
}

static int present(struct req *r, struct rep *out)
{
	if (!g.open)
		return -ENODEV;
	if (panel())
		return -EIO;
	int err = canvas_take();
	if (err)
		return err;
	if (r->a[0] & 1)
		out->a[0] = brightest(g.canvas.p, (size_t)g.cw * g.ch) + 1;
	g.canvas_shown = 1;
	g.fx_shown = 0;
	g.fx_nasked = 0;
	g.fx_niasked = 0;
	if (g.fb >= 0 && (r->a[0] & 3) == 2) {
		later = redraw_later;
		g.later_op = OP_PRESENT;
		g.later_serial = 0;
		return 0;
	}
	if (!draw_canvas(0, 0, 0, g.cw, g.ch))
		return -EINVAL;
	return show_ex((r->a[0] & 3) != 2);
}

static int present_frame(struct req *r, int *fd)
{
	if (!g.open)
		return -ENODEV;
	uint32_t w = r->a[0], h = r->a[1];
	if (!side_ok(w) || !side_ok(h))
		return -EINVAL;
	int had = g.frame.fd;
	int err = shm_take(&g.frame, fd, (uint64_t)w * h * 4);
	if (err)
		return err;
	if (panel())
		return -EIO;
	// Explicitly select GL_TEXTURE0 and drain stale errors before creating/importing/uploading
	// frame_tex so no prior multi-texture FX draw leaves a higher unit active and upload errors
	// are caught immediately before any overlay canvas_take() can drain them.
	while (glGetError() != GL_NO_ERROR)
		;
	glActiveTexture(GL_TEXTURE0);
	// The frame where it is, as the canvas is, when its buffer or size is new; else uploaded.
	if (g.frame.fd != had || w != g.fw || h != g.fh) {
		if (g.frame_tex)
			glDeleteTextures(1, &g.frame_tex);
		g.frame_tex = texture();
		if (g.frame_img != EGL_NO_IMAGE_KHR)
			destroy_image(g.dpy, g.frame_img);
		g.frame_img = g.fb >= 0 ? image_of(g.frame.fd, w, h, 0) : EGL_NO_IMAGE_KHR;
		if (g.frame_img != EGL_NO_IMAGE_KHR) {
			image_texture(GL_TEXTURE_2D, g.frame_img);
			if (glGetError() != GL_NO_ERROR) {
				destroy_image(g.dpy, g.frame_img);
				g.frame_img = EGL_NO_IMAGE_KHR;
			}
		}
		if (g.frame_img == EGL_NO_IMAGE_KHR)
			glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, w, h, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
		g.fw = w, g.fh = h;
	}
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.frame_tex);
	if (g.frame_img == EGL_NO_IMAGE_KHR) {
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, w, h, GL_RGBA, GL_UNSIGNED_BYTE, g.frame.p);
		if (glGetError() != GL_NO_ERROR) {
			g.fw = g.fh = 0; // force a fresh allocation next time
			set_err(ERR_CLASS_GL, 0);
			return -EIO;
		}
	}
	GLuint prog = panel_program(1, 0);
	if (!prog)
		return -EINVAL;
	glUseProgram(prog);
	glUniform1i(glGetUniformLocation(prog, "frame"), 0);
	glUniform1f(glGetUniformLocation(prog, "bgra"), r->a[6] & 1);
	panel_uniforms(prog);
	g.canvas_shown = 0;
	g.fx_shown = 0;
	g.fx_nasked = 0;
	g.fx_niasked = 0;
	quad();
	if (r->a[4] > r->a[2] && r->a[5] > r->a[3]) {
		// The controls: the canvas's rectangle, premultiplied, over the frame.
		if (!(r->a[6] & 2)) {
			if ((err = canvas_take()))
				return err;
		}
		glEnable(GL_BLEND);
		glBlendFunc(GL_ONE, GL_ONE_MINUS_SRC_ALPHA);
		int drawn = draw_canvas(1, r->a[2], r->a[3], r->a[4], r->a[5]);
		glDisable(GL_BLEND);
		if (!drawn)
			return -EINVAL;
	}
	return show();
}


// ---- MM21 ----
//
// The decoder's frame is MM21: the Y plane is a raster of tiles 16 bytes wide and 32 rows tall (512 bytes,
// a tile's rows one after the other), laid out row by row across the buffer; the UV plane follows at
// buf w * buf h, NV12 (Cb, Cr) in tiles 16 bytes wide and 16 rows tall (256 bytes, 8 chroma pixels
// across), the same number of tiles as the Y plane, in the same order.
//
// Uploaded as it is, the planes' bytes are one run of nt tiles, nt = (buf w / 16) * (buf h / 32). Cut
// into rows of k tiles that run is a texture of k * 512 texels by ceil(nt / k) rows for Y
// (GL_LUMINANCE), k * 128 by the same rows for UV (GL_LUMINANCE_ALPHA, a texel being Cb, Cr): texel
// (x, row) holds the byte at (row * k * 512 + x), so the upload is a plain copy of rows, no
// rearranging, and k is the least power of two that keeps the rows within GL_MAX_TEXTURE_SIZE (1 for
// 1080p when the limit is 4096: 120 * 34 = 4080 rows of 512).
//
// The shader finds the byte of luma pixel (px, py) as
//	t   = floor(py / 32) * tpr + floor(px / 16)	tile number, tpr = buf w / 16 tiles a row
//	row = floor(t / k), tk = t - k * row		its texture row, its place in the row
//	x   = tk * 512 + (py mod 32) * 16 + (px mod 16)
// and a chroma pixel (cx, cy) as
//	t   = floor(cy / 16) * tpr + floor(cx / 8), x = tk * 128 + (cy mod 16) * 8 + (cx mod 8).
// Exact on a highp float (24-bit mantissa, as the T720's fragment unit has): every value above is an
// integer under 2^17 (tile numbers under 2^13, x under 2^13 times k), the divisions are by powers of two,
// so floor() of them is exact, and k is a power of two too. The sample's coordinate is
// (x + 0.5) / width, (row + 0.5) / rows: half a texel from any edge, where an error of 1e-7 of a texel
// is nothing next to the half a texel nearest sampling has to spare.
// Not a texture's size but the GPU's own fixed-point sampling of it is what could be off, by 1/256 of a
// texel on a Mali, far under the half.
static const char *fs_mm21 =
	"precision highp float;\n"
	"varying highp vec2 uv;\n"
	"uniform sampler2D ytex, uvtex;\n"
	"uniform float panelw, panelh, rotated;\n"
	"uniform vec4 dst;\n"		// the destination's x0, y0, x1, y1 in canvas pixels
	"uniform vec4 crop;\n"		// the crop's x, y, w, h in source pixels
	"uniform vec2 scale;\n"	// source pixels a canvas pixel
	"uniform vec4 geo;\n"		// tiles a row, tiles a texture row (k), Y texture width, rows
	"uniform vec4 csc;\n"		// luma's multiplier and offset, chroma's multiplier and offset
	"uniform vec4 coef;\n"		// Cr into R, Cb into G, Cr into G, Cb into B
	LIFT_GLSL
	TONE_GLSL
	"vec2 tile(vec2 q, vec2 size) {\n"	// q the pixel, size the tile's: the tile's x in the texture, row
	"  vec2 t = floor(q / size);\n"
	"  float n = t.y * geo.x + t.x;\n"
	"  float row = floor(n / geo.y);\n"
	"  return vec2(n - geo.y * row, row);\n"
	"}\n"
	"float ys(vec2 q) {\n"
	"  vec2 t = tile(q, vec2(16.0, 32.0));\n"
	"  vec2 r = q - floor(q / vec2(16.0, 32.0)) * vec2(16.0, 32.0);\n"
	"  float x = t.x * 512.0 + r.y * 16.0 + r.x;\n"
	"  return texture2D(ytex, vec2((x + 0.5) / geo.z, (t.y + 0.5) / geo.w)).r;\n"
	"}\n"
	"vec2 cs(vec2 q) {\n"
	"  vec2 t = tile(q, vec2(8.0, 16.0));\n"
	"  vec2 r = q - floor(q / vec2(8.0, 16.0)) * vec2(8.0, 16.0);\n"
	"  float x = t.x * 128.0 + r.y * 8.0 + r.x;\n"
	"  return texture2D(uvtex, vec2((x + 0.5) / (geo.z * 0.25), (t.y + 0.5) / geo.w)).ra;\n"
	"}\n"
	"void main() {\n"
	"  vec2 p = vec2(uv.x * panelw, (1.0 - uv.y) * panelh);\n"
	"  vec2 c = rotated > 0.5 ? vec2(p.y, panelw - p.x) : p;\n"
	"  if (c.x < dst.x || c.y < dst.y || c.x >= dst.z || c.y >= dst.w) {\n"
	"    gl_FragColor = vec4(0.0, 0.0, 0.0, 1.0);\n"
	"    return;\n"
	"  }\n"
	"  vec2 s = crop.xy + (c - dst.xy) * scale;\n"
	"  vec2 lo = crop.xy, hi = crop.xy + crop.zw - 1.0;\n"
	"  vec2 clo = floor(lo * 0.5), chi = floor(hi * 0.5);\n"
	"#ifdef NEAREST\n"
	"  float y = ys(clamp(floor(s), lo, hi));\n"
	"  vec2 k = cs(clamp(floor(s * 0.5), clo, chi));\n"
	"#else\n"
	"  vec2 u = s - 0.5, i = floor(u), f = u - i;\n"
	"  vec2 a = clamp(i, lo, hi), b = clamp(i + 1.0, lo, hi);\n"
	"  float y = mix(mix(ys(a), ys(vec2(b.x, a.y)), f.x), mix(ys(vec2(a.x, b.y)), ys(b), f.x), f.y);\n"
	"  vec2 cu = s * 0.5 - 0.5, ci = floor(cu), cf = cu - ci;\n"
	"  vec2 ca = clamp(ci, clo, chi), cb = clamp(ci + 1.0, clo, chi);\n"
	"  vec2 k = mix(mix(cs(ca), cs(vec2(cb.x, ca.y)), cf.x), mix(cs(vec2(ca.x, cb.y)), cs(cb), cf.x), cf.y);\n"
	"#endif\n"
	"  float l = y * csc.x + csc.y;\n"
	"  float cb2 = k.x * csc.z + csc.w, cr2 = k.y * csc.z + csc.w;\n"
	"  vec3 v = clamp(vec3(l + coef.x * cr2, l + coef.y * cb2 + coef.z * cr2, l + coef.w * cb2), 0.0, 1.0);\n"
	"#ifdef LIFT\n"
	"  v = lift(v, p);\n"
	"#endif\n"
	"#ifdef TONE\n"
	"  v = tone(v);\n"
	"#endif\n"
	"  gl_FragColor = vec4(v, 1.0);\n"
	"}\n";

enum { MM_709 = 1, MM_FULL = 2, MM_NEAREST = 4 };

struct mm21 {
	uint32_t bw, bh, cx, cy, cw, ch, flags;
	int nv12; // linear NV12 (bw x bh, even), not MM21
	const uint8_t *src; // the frame's bytes
};

// mm21_args reads the geometry common to both ops from a[0..2], and checks it.
static int mm21_args(const uint32_t *a, struct mm21 *m, int nv12)
{
	m->nv12 = nv12;
	m->bw = a[0] & 0xffff, m->bh = (a[0] >> 16) & 0x3fff;
	m->cx = a[1] & 0xffff, m->cy = (a[1] >> 16) & 0x3fff;
	m->cw = a[2] & 0xffff, m->ch = a[2] >> 16;
	if (!side_ok(m->bw) || !side_ok(m->bh) || (nv12 ? (m->bw | m->bh) % 2 : (m->bw % 16 || m->bh % 32)) || !m->cw || !m->ch ||
	    m->cx + m->cw > m->bw || m->cy + m->ch > m->bh)
		return -EINVAL;
	return 0;
}

static GLuint nv12_program(int v);
static int nv12_clamp_needed(const struct mm21 *m);
static int nv12_load(const struct mm21 *m);
static void nv12_draw(GLuint prog, const struct mm21 *m, const float *dst);

// mm21_load puts the frame in g.mm on the GPU: new textures when the buffer's size is new, then the
// planes' rows. Needs the GL context.
static int mm21_load(const struct mm21 *m)
{
	if (m->nv12)
		return nv12_load(m);
	uint32_t nt = m->bw / 16 * (m->bh / 32);
	if (m->bw != g.mm_bw || m->bh != g.mm_bh) {
		GLint max = 0;
		glGetIntegerv(GL_MAX_TEXTURE_SIZE, &max);
		if (getenv("TECHO5_GPU_MM21_MAXTEX")) // a test's smaller limit, to take the paths a small GPU takes
			max = atoi(getenv("TECHO5_GPU_MM21_MAXTEX"));
		uint32_t k = 1;
		g.mm_bw = 0; // not valid until both textures are made
		while ((nt + k - 1) / k > (uint32_t)max)
			k *= 2;
		if (k * 512 > (uint32_t)max)
			return -EINVAL;
		uint32_t th = (nt + k - 1) / k;
		if (!g.mm_ytex) {
			g.mm_ytex = texture();
			g.mm_uvtex = texture();
		}
		glGetError(); // anything left from before is not this frame's
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, g.mm_ytex);
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE, k * 512, th, 0, GL_LUMINANCE, GL_UNSIGNED_BYTE, NULL);
		glBindTexture(GL_TEXTURE_2D, g.mm_uvtex);
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE_ALPHA, k * 128, th, 0, GL_LUMINANCE_ALPHA, GL_UNSIGNED_BYTE, NULL);
		if (glGetError() != GL_NO_ERROR)
			return -ENOMEM;
		g.mm_bw = m->bw, g.mm_bh = m->bh, g.mm_k = k, g.mm_th = th;
	}
	glGetError();
	uint32_t k = g.mm_k, full = nt / k, rest = nt % k;
	const uint8_t *y = m->src, *uvp = y + (size_t)m->bw * m->bh;
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.mm_ytex);
	if (full)
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, k * 512, full, GL_LUMINANCE, GL_UNSIGNED_BYTE, y);
	if (rest)
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, full, rest * 512, 1, GL_LUMINANCE, GL_UNSIGNED_BYTE,
				y + (size_t)full * k * 512);
	glBindTexture(GL_TEXTURE_2D, g.mm_uvtex);
	if (full)
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, k * 128, full, GL_LUMINANCE_ALPHA, GL_UNSIGNED_BYTE, uvp);
	if (rest)
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, full, rest * 128, 1, GL_LUMINANCE_ALPHA, GL_UNSIGNED_BYTE,
				uvp + (size_t)full * k * 256);
	return glGetError() == GL_NO_ERROR ? 0 : -EIO;
}

// mm21_program is the shader for a variant: V_LIFT and V_TONE as the panel's, 4 for nearest sampling.
static GLuint mm21_program(const struct mm21 *m, int v)
{
	if (m->nv12)
		return nv12_program((v & 3) | (nv12_clamp_needed(m) ? 8 : 0));
	if (!g.p_mm21[v]) {
		char defines[64];
		snprintf(defines, sizeof(defines), "%s%s%s", v & V_LIFT ? "#define LIFT\n" : "",
			 v & V_TONE ? "#define TONE\n" : "", v & 4 ? "#define NEAREST\n" : "");
		g.p_mm21[v] = program(vs_quad, defines, fs_mm21);
	}
	return g.p_mm21[v];
}

// mm21_draw sets prog's uniforms for the frame m drawn into dst (x0, y0, x1, y1, in canvas pixels) and
// draws a quad. The panel's own uniforms (panel_uniforms) are the caller's.
static void mm21_draw(GLuint prog, const struct mm21 *m, const float *dst)
{
	if (m->nv12) {
		nv12_draw(prog, m, dst);
		return;
	}
	int full = m->flags & MM_FULL;
	// BT.709 and BT.601 (Kr, Kb): R = Y + 2(1-Kr) Cr, B = Y + 2(1-Kb) Cb, G = Y - (2 Kb(1-Kb)/Kg) Cb - (2 Kr(1-Kr)/Kg) Cr.
	static const float c709[4] = { 1.5748f, -0.187324f, -0.468124f, 1.8556f };
	static const float c601[4] = { 1.402f, -0.344136f, -0.714136f, 1.772f };
	const float *cf = m->flags & MM_709 ? c709 : c601;
	glUseProgram(prog);
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.mm_ytex);
	glActiveTexture(GL_TEXTURE1);
	glBindTexture(GL_TEXTURE_2D, g.mm_uvtex);
	glUniform1i(glGetUniformLocation(prog, "ytex"), 0);
	glUniform1i(glGetUniformLocation(prog, "uvtex"), 1);
	glUniform4f(glGetUniformLocation(prog, "dst"), dst[0], dst[1], dst[2], dst[3]);
	glUniform4f(glGetUniformLocation(prog, "crop"), m->cx, m->cy, m->cw, m->ch);
	glUniform2f(glGetUniformLocation(prog, "scale"), m->cw / (dst[2] - dst[0]), m->ch / (dst[3] - dst[1]));
	glUniform4f(glGetUniformLocation(prog, "geo"), m->bw / 16, g.mm_k, g.mm_k * 512, g.mm_th);
	if (full)
		glUniform4f(glGetUniformLocation(prog, "csc"), 1, 0, 1, -128.0f / 255);
	else
		glUniform4f(glGetUniformLocation(prog, "csc"), 255.0f / 219, -16.0f / 219, 255.0f / 224, -128.0f / 224);
	glUniform4f(glGetUniformLocation(prog, "coef"), cf[0], cf[1], cf[2], cf[3]);
	glActiveTexture(GL_TEXTURE0);
	quad();
}

// ---- linear NV12 ----
//
// Drawn on an exact destination rectangle via vs_rect so letterboxed bars pay zero fragment cost
// and need no per-pixel bounds branch. Source texel coords interpolate directly from v_uv.
static const char *fs_nv12 =
	"#ifdef NO_HIGHP\n"
	"precision mediump float;\n"
	"#else\n"
	"precision highp float;\n"
	"#endif\n"
	"varying vec2 v_pp;\n"
	"varying vec2 v_uv;\n"
	"uniform sampler2D ytex, uvtex;\n"
	"uniform vec4 crop;\n"
	"uniform vec4 ylim, climit;\n"	// CLAMP: luma's and chroma's lowest and highest coordinate, in their texels
	"uniform vec4 isz;\n"		// 1 / luma size, 1 / chroma size
	"uniform vec4 csc;\n"
	"uniform vec4 coef;\n"
	LIFT_GLSL
	TONE_GLSL
	"void main() {\n"
	"  vec2 s0 = crop.xy + v_uv * crop.zw;\n"
	"#ifdef CLAMP\n"
	"  vec2 s = clamp(s0, ylim.xy, ylim.zw) * isz.xy;\n"
	"  vec2 cs = clamp(s0 * 0.5, climit.xy, climit.zw) * isz.zw;\n"
	"#else\n"
	"  vec2 s = s0 * isz.xy;\n"
	"  vec2 cs = s;\n"
	"#endif\n"
	"  float l = texture2D(ytex, s).r * csc.x + csc.y;\n"
	"#ifdef DMABUF_UV\n"
	"  vec2 k = texture2D(uvtex, cs).rg * csc.z + csc.w;\n"
	"#else\n"
	"  vec2 k = texture2D(uvtex, cs).ra * csc.z + csc.w;\n"
	"#endif\n"
	"  vec3 v = clamp(vec3(l + coef.x * k.y, l + coef.y * k.x + coef.z * k.y, l + coef.w * k.x), 0.0, 1.0);\n"
	"#ifdef LIFT\n"
	"  v = lift(v, v_pp);\n"
	"#endif\n"
	"#ifdef TONE\n"
	"  v = tone(v);\n"
	"#endif\n"
	"  gl_FragColor = vec4(v, 1.0);\n"
	"}\n";

// Align linear NV12 GL texture width using the dedicated nv12_stride_align quirk capability
// (completely decoupled from partial_upload_pct). On Mali-T720 Panfrost and unknown GPUs this
// defaults to 64 bytes so streaming LUMINANCE/LUMINANCE_ALPHA textures never trigger linear BO
// under-allocation TRANSLATION_FAULTs when Panfrost transitions from u-interleaved to linear.
static uint32_t nv12_tex_width(uint32_t bw)
{
	uint32_t align = g.caps.nv12_stride_align;
	if (align > 1) {
		uint32_t tw = (bw + align - 1u) & ~(align - 1u);
		if (!g.caps.max_tex_size || tw <= g.caps.max_tex_size)
			return tw;
	}
	return bw;
}

// The clamp to the crop is needed only when the crop is less than the allocated texture: a frame
// aligned to nv12_tex_width needs none, saving ~1.3 ms a draw on the T720.
static int nv12_clamp_needed(const struct mm21 *m)
{
	return m->cx || m->cy || m->cw != nv12_tex_width(m->bw) || m->ch != m->bh;
}

static GLuint nv12_program(int v)
{
	if (!g.p_nv12[v]) {
		char defines[128];
		snprintf(defines, sizeof(defines), "%s%s%s%s%s",
			 !(g.caps.flags & CAP_HIGHP_FRAG) ? "#define NO_HIGHP\n" : "",
			 v & V_LIFT ? "#define LIFT\n" : "",
			 v & V_TONE ? "#define TONE\n" : "",
			 v & 8 ? "#define CLAMP\n" : "",
			 v & 16 ? "#define DMABUF_UV\n" : "");
		g.p_nv12[v] = program(vs_rect, defines, fs_nv12);
	}
	return g.p_nv12[v];
}

// nv12_load puts the crop's rows of the frame on the GPU: textures made once per size, a size
// change the only time they are allocated, and only the rows the crop shows sent. TECHO5_GPU_UPLOAD=image
// sends them with glTexImage2D instead (a fresh storage each time), to compare what the driver likes.
static int nv12_load(const struct mm21 *m)
{
	int nearest = m->flags & MM_NEAREST;
	uint32_t tw = nv12_tex_width(m->bw);
	if (m->bw != g.nv_w || m->bh != g.nv_h || tw != g.nv_tex_w || !g.nv_ytex) {
		uint32_t max = g.caps.max_tex_size ? g.caps.max_tex_size : 2048;
		if (tw > max || m->bh > max) {
			set_err(ERR_CLASS_PROTO, 0);
			return -EINVAL;
		}
		if (!g.nv_ytex) {
			g.nv_ytex = texture();
			g.nv_uvtex = texture();
		}
		g.nv_w = g.nv_h = g.nv_tex_w = 0; // not valid until both textures are made
		g.nv_nearest = -1;
		glGetError(); // anything left from before is not this frame's
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, g.nv_ytex);
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE, tw, m->bh, 0, GL_LUMINANCE, GL_UNSIGNED_BYTE, NULL);
		glBindTexture(GL_TEXTURE_2D, g.nv_uvtex);
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE_ALPHA, tw / 2, m->bh / 2, 0, GL_LUMINANCE_ALPHA,
			     GL_UNSIGNED_BYTE, NULL);
		if (glGetError() != GL_NO_ERROR) {
			set_err(ERR_CLASS_GL, 0);
			return -ENOMEM;
		}
		g.nv_w = m->bw, g.nv_h = m->bh, g.nv_tex_w = tw;
		update_gl_est_bytes();
	}
	glGetError();
	if (nearest != g.nv_nearest) {
		GLint f = nearest ? GL_NEAREST : GL_LINEAR;
		glBindTexture(GL_TEXTURE_2D, g.nv_ytex);
		glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, f);
		glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, f);
		glBindTexture(GL_TEXTURE_2D, g.nv_uvtex);
		glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, f);
		glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, f);
		g.nv_nearest = nearest;
	}
	const uint8_t *y = m->src, *uvp = y + (size_t)m->bw * m->bh;
	uint32_t y0 = m->cy, y1 = m->cy + m->ch, c0 = y0 / 2, c1 = (y1 + 1) / 2;
	uint32_t pct = g.caps.partial_upload_pct ? g.caps.partial_upload_pct : 50;
	if (pct < 100 && m->ch * 100 >= m->bh * pct)
		y0 = 0, y1 = m->bh, c0 = 0, c1 = m->bh / 2;
	static int whole = -1;
	if (whole < 0) {
		const char *u = getenv("TECHO5_GPU_UPLOAD");
		whole = u && !strcmp(u, "image");
	}
	int use_whole = whole && tw == m->bw;
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.nv_ytex);
	if (use_whole) {
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE, m->bw, m->bh, 0, GL_LUMINANCE, GL_UNSIGNED_BYTE, y);
		g.metrics.upload_bytes += (uint64_t)m->bw * m->bh;
	} else {
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, y0, m->bw, y1 - y0, GL_LUMINANCE, GL_UNSIGNED_BYTE, y + (size_t)y0 * m->bw);
		g.metrics.upload_bytes += (uint64_t)m->bw * (y1 - y0);
	}
	glBindTexture(GL_TEXTURE_2D, g.nv_uvtex);
	if (use_whole) {
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE_ALPHA, m->bw / 2, m->bh / 2, 0, GL_LUMINANCE_ALPHA,
			     GL_UNSIGNED_BYTE, uvp);
		g.metrics.upload_bytes += (uint64_t)m->bw * (m->bh / 2);
	} else {
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, c0, m->bw / 2, c1 - c0, GL_LUMINANCE_ALPHA, GL_UNSIGNED_BYTE,
				uvp + (size_t)c0 * m->bw);
		g.metrics.upload_bytes += (uint64_t)m->bw * (c1 - c0);
	}
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, 0);
		return -EIO;
	}
	return 0;
}

static void nv12_draw_tex(GLuint prog, GLuint ytex, GLuint uvtex, uint32_t tw, const struct mm21 *m, const float *dst)
{
	static const float c709[4] = { 1.5748f, -0.187324f, -0.468124f, 1.8556f };
	static const float c601[4] = { 1.402f, -0.344136f, -0.714136f, 1.772f };
	const float *cf = m->flags & MM_709 ? c709 : c601;
	glUseProgram(prog);
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, ytex);
	glActiveTexture(GL_TEXTURE1);
	glBindTexture(GL_TEXTURE_2D, uvtex);
	glUniform1i(glGetUniformLocation(prog, "ytex"), 0);
	glUniform1i(glGetUniformLocation(prog, "uvtex"), 1);
	glUniform4f(glGetUniformLocation(prog, "rect"), dst[0], dst[1], dst[2], dst[3]);
	glUniform4f(glGetUniformLocation(prog, "crop"), m->cx, m->cy, m->cw, m->ch);
	if (nv12_clamp_needed(m) || tw != m->bw) {
		glUniform4f(glGetUniformLocation(prog, "ylim"), m->cx + 0.5f, m->cy + 0.5f, m->cx + m->cw - 0.5f, m->cy + m->ch - 0.5f);
		glUniform4f(glGetUniformLocation(prog, "climit"), floorf(m->cx * 0.5f) + 0.5f, floorf(m->cy * 0.5f) + 0.5f,
			    floorf((m->cx + m->cw - 1) * 0.5f) + 0.5f, floorf((m->cy + m->ch - 1) * 0.5f) + 0.5f);
	}
	glUniform4f(glGetUniformLocation(prog, "isz"), 1.0f / tw, 1.0f / m->bh, 2.0f / tw, 2.0f / m->bh);
	if (m->flags & MM_FULL)
		glUniform4f(glGetUniformLocation(prog, "csc"), 1, 0, 1, -128.0f / 255);
	else
		glUniform4f(glGetUniformLocation(prog, "csc"), 255.0f / 219, -16.0f / 219, 255.0f / 224, -128.0f / 224);
	glUniform4f(glGetUniformLocation(prog, "coef"), cf[0], cf[1], cf[2], cf[3]);
	glActiveTexture(GL_TEXTURE0);
	rect_quad();
}

static void nv12_draw(GLuint prog, const struct mm21 *m, const float *dst)
{
	uint32_t tw = g.nv_tex_w ? g.nv_tex_w : m->bw;
	nv12_draw_tex(prog, g.nv_ytex, g.nv_uvtex, tw, m, dst);
}

static void video_slot_clear(struct video_slot *vs)
{
	if (vs->y_img && vs->y_img != EGL_NO_IMAGE_KHR && destroy_image)
		destroy_image(g.dpy, vs->y_img);
	if (vs->uv_img && vs->uv_img != EGL_NO_IMAGE_KHR && destroy_image)
		destroy_image(g.dpy, vs->uv_img);
	if (vs->y_tex)
		glDeleteTextures(1, &vs->y_tex);
	if (vs->uv_tex)
		glDeleteTextures(1, &vs->uv_tex);
	if (vs->mem.p)
		munmap(vs->mem.p, vs->mem.size);
	if (vs->mem.fd >= 0)
		close(vs->mem.fd);
	if (vs->raw_fd >= 0)
		close(vs->raw_fd);
	memset(vs, 0, sizeof(*vs));
	vs->mem.fd = -1;
	vs->raw_fd = -1;
}

static int video_slot_set(struct req *r, int *fd)
{
	uint32_t idx = r->a[0], size = r->a[1], gen = r->a[2], flags = r->a[3];
	if (idx >= VIDEO_SLOTS) {
		set_err(ERR_CLASS_PROTO, idx);
		return -EINVAL;
	}
	struct video_slot *vs = &g.vslots[idx];
	if (flags & VIDEO_SLOT_UNREG) {
		video_slot_clear(vs);
		return 0;
	}
	if (!size || *fd < 0) {
		set_err(ERR_CLASS_PROTO, idx);
		return -EINVAL;
	}
	video_slot_clear(vs);
	if (flags & VIDEO_SLOT_DMABUF) {
		if (!(g.caps.flags & CAP_DMABUF_VIDEO)) {
			set_err(ERR_CLASS_PROTO, idx);
			return -ENOSYS;
		}
		vs->raw_fd = *fd;
		*fd = -1;
		vs->is_dmabuf = 1;
	} else {
		int err = shm_take(&vs->mem, fd, size);
		if (err) {
			set_err(ERR_CLASS_PROTO, idx);
			return err;
		}
	}
	vs->size = size;
	vs->gen = gen;
	vs->active = 1;
	return 0;
}

static int video_slot_import_dmabuf(struct video_slot *vs, uint32_t w, uint32_t h, int nearest)
{
	if (!(g.caps.flags & CAP_DMABUF_VIDEO) || vs->raw_fd < 0)
		return -ENOSYS;
	if (vs->y_img == EGL_NO_IMAGE_KHR || !vs->y_img || vs->w != w || vs->h != h) {
		if (vs->y_img && vs->y_img != EGL_NO_IMAGE_KHR)
			destroy_image(g.dpy, vs->y_img);
		if (vs->uv_img && vs->uv_img != EGL_NO_IMAGE_KHR)
			destroy_image(g.dpy, vs->uv_img);
		vs->y_img = vs->uv_img = EGL_NO_IMAGE_KHR;
		const EGLint yattrs[] = {
			EGL_WIDTH, (EGLint)w, EGL_HEIGHT, (EGLint)h,
			EGL_LINUX_DRM_FOURCC_EXT, (EGLint)FOURCC('R', '8', ' ', ' '),
			EGL_DMA_BUF_PLANE0_FD_EXT, vs->raw_fd,
			EGL_DMA_BUF_PLANE0_OFFSET_EXT, 0,
			EGL_DMA_BUF_PLANE0_PITCH_EXT, (EGLint)w,
			EGL_NONE };
		const EGLint uvattrs[] = {
			EGL_WIDTH, (EGLint)(w / 2), EGL_HEIGHT, (EGLint)(h / 2),
			EGL_LINUX_DRM_FOURCC_EXT, (EGLint)FOURCC('G', 'R', '8', '8'),
			EGL_DMA_BUF_PLANE0_FD_EXT, vs->raw_fd,
			EGL_DMA_BUF_PLANE0_OFFSET_EXT, (EGLint)((size_t)w * h),
			EGL_DMA_BUF_PLANE0_PITCH_EXT, (EGLint)w,
			EGL_NONE };
		vs->y_img = create_image(g.dpy, EGL_NO_CONTEXT, EGL_LINUX_DMA_BUF_EXT, NULL, yattrs);
		vs->uv_img = create_image(g.dpy, EGL_NO_CONTEXT, EGL_LINUX_DMA_BUF_EXT, NULL, uvattrs);
		if (vs->y_img == EGL_NO_IMAGE_KHR || vs->uv_img == EGL_NO_IMAGE_KHR) {
			if (vs->y_img && vs->y_img != EGL_NO_IMAGE_KHR) destroy_image(g.dpy, vs->y_img);
			if (vs->uv_img && vs->uv_img != EGL_NO_IMAGE_KHR) destroy_image(g.dpy, vs->uv_img);
			vs->y_img = vs->uv_img = EGL_NO_IMAGE_KHR;
			return -ENOSYS;
		}
		if (!vs->y_tex) {
			vs->y_tex = texture();
			vs->uv_tex = texture();
		}
		glGetError();
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, vs->y_tex);
		image_texture(GL_TEXTURE_2D, vs->y_img);
		glBindTexture(GL_TEXTURE_2D, vs->uv_tex);
		image_texture(GL_TEXTURE_2D, vs->uv_img);
		if (glGetError() != GL_NO_ERROR) {
			if (vs->y_img && vs->y_img != EGL_NO_IMAGE_KHR) destroy_image(g.dpy, vs->y_img);
			if (vs->uv_img && vs->uv_img != EGL_NO_IMAGE_KHR) destroy_image(g.dpy, vs->uv_img);
			vs->y_img = vs->uv_img = EGL_NO_IMAGE_KHR;
			set_err(ERR_CLASS_PROTO, 0);
			return -ENOSYS;
		}
		vs->w = w, vs->h = h;
	}
	GLint f = nearest ? GL_NEAREST : GL_LINEAR;
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, vs->y_tex);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, f);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, f);
	glBindTexture(GL_TEXTURE_2D, vs->uv_tex);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, f);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, f);
	return 0;
}

static int present_video_common(const struct mm21 *m, const float *d, uint32_t ox0, uint32_t oy0,
				uint32_t ox1, uint32_t oy1, int skip_over, struct video_slot *dmabuf_slot)
{
	if (panel()) {
		set_err(ERR_CLASS_DEVICE, 0);
		return -EIO;
	}
	int err = 0;
	int use_dmabuf = dmabuf_slot && dmabuf_slot->is_dmabuf;
	if (use_dmabuf) {
		if (!m->nv12) {
			set_err(ERR_CLASS_PROTO, 0);
			return -ENOSYS;
		}
		err = video_slot_import_dmabuf(dmabuf_slot, m->bw, m->bh, m->flags & MM_NEAREST);
		if (err) {
			set_err(ERR_CLASS_PROTO, 0);
			return err;
		}
	} else {
		err = mm21_load(m);
		if (err)
			return err;
	}
	int pv = (g.gain > 1 ? V_LIFT : 0) | (g.eff_tone_on ? V_TONE : 0) | (m->flags & MM_NEAREST ? 4 : 0);
	GLuint prog;
	if (use_dmabuf) {
		int clamp = m->cx || m->cy || m->cw != m->bw || m->ch != m->bh;
		prog = nv12_program((pv & 3) | (clamp ? 8 : 0) | 16);
	} else {
		prog = mm21_program(m, pv);
	}
	if (!prog) {
		set_err(ERR_CLASS_SHADER, 0);
		return -EINVAL;
	}
	// Clear panel once to black (or the affine filter's black floor) only when the video
	// destination does not cover the full canvas.
	if (m->nv12 && (d[0] > 0 || d[1] > 0 || d[2] < g.cw || d[3] < g.ch)) {
		if (g.eff_tone_on) {
			float off[3];
			eff_tone_offset(off);
			glClearColor(off[0], off[1], off[2], 1.0f);
		} else {
			glClearColor(0.0f, 0.0f, 0.0f, 1.0f);
		}
		glClear(GL_COLOR_BUFFER_BIT);
	}
	glUseProgram(prog);
	panel_uniforms(prog);
	glUniform1f(glGetUniformLocation(prog, "rotated"), g.rotated);
	g.canvas_shown = 0;
	g.fx_shown = 0;
	g.fx_nasked = 0;
	g.fx_niasked = 0;
	if (use_dmabuf)
		nv12_draw_tex(prog, dmabuf_slot->y_tex, dmabuf_slot->uv_tex, m->bw, m, d);
	else
		mm21_draw(prog, m, d);
	if (ox1 > ox0 && oy1 > oy0) {
		if (!skip_over) {
			int cerr = canvas_take();
			if (cerr)
				return cerr;
		}
		glEnable(GL_BLEND);
		glBlendFunc(GL_ONE, GL_ONE_MINUS_SRC_ALPHA);
		int drawn = draw_canvas(1, ox0, oy0, ox1, oy1);
		glDisable(GL_BLEND);
		if (!drawn)
			return -EINVAL;
	}
	return show();
}

static int present_mm21(struct req *r, int *fd, int nv12)
{
	if (!g.open) {
		set_err(ERR_CLASS_DEVICE, 0);
		return -ENODEV;
	}
	struct mm21 m;
	int err = mm21_args(r->a, &m, nv12);
	if (err) {
		set_err(ERR_CLASS_PROTO, 0);
		return err;
	}
	m.flags = (r->a[0] >> 30 & 1 ? MM_709 : 0) | (r->a[0] >> 31 ? MM_FULL : 0) | (r->a[1] >> 31 ? MM_NEAREST : 0);
	float d[4] = { r->a[3] & 0xffff, r->a[3] >> 16, r->a[4] & 0xffff, r->a[4] >> 16 };
	if (d[2] <= d[0] || d[3] <= d[1] || d[2] > g.cw || d[3] > g.ch) {
		set_err(ERR_CLASS_PROTO, 0);
		return -EINVAL;
	}
	if ((err = shm_take(&g.mm, fd, (uint64_t)m.bw * m.bh * 3 / 2))) {
		set_err(ERR_CLASS_PROTO, 0);
		return err;
	}
	m.src = g.mm.p;
	uint32_t x0 = r->a[5] & 0xffff, y0 = r->a[5] >> 16, x1 = r->a[6] & 0xffff, y1 = r->a[6] >> 16;
	return present_video_common(&m, d, x0, y0, x1, y1, (r->a[1] & (1u << 30)) != 0, NULL);
}

static int present_video_slot(struct req *r)
{
	if (!g.open) {
		set_err(ERR_CLASS_DEVICE, 0);
		return -ENODEV;
	}
	uint32_t bw = r->a[0] & 0x3fffu, bh = (r->a[0] >> 14) & 0x3fffu;
	uint32_t cx = r->a[1] & 0x3fffu, cy = (r->a[1] >> 14) & 0x3fffu;
	uint32_t idx = (r->a[1] >> 28) & 0xfu;
	uint32_t cw = r->a[2] & 0x3fffu, ch = (r->a[2] >> 14) & 0x3fffu;
	int is_dmabuf = (r->a[2] >> 28) & 1;
	int nv12 = (r->a[2] >> 29) & 1;
	float d[4] = {
		(float)(r->a[3] & 0x3fffu), (float)((r->a[3] >> 14) & 0x3fffu),
		(float)(r->a[4] & 0x3fffu), (float)((r->a[4] >> 14) & 0x3fffu),
	};
	uint32_t gen16 = ((r->a[3] >> 28) & 0xfu) | (((r->a[4] >> 28) & 0xfu) << 4) |
			 (((r->a[5] >> 28) & 0xfu) << 8) | (((r->a[6] >> 28) & 0xfu) << 12);
	uint32_t ox0 = r->a[5] & 0x3fffu, oy0 = (r->a[5] >> 14) & 0x3fffu;
	uint32_t ox1 = r->a[6] & 0x3fffu, oy1 = (r->a[6] >> 14) & 0x3fffu;
	if (idx >= VIDEO_SLOTS || !g.vslots[idx].active) {
		set_err(ERR_CLASS_PROTO, idx);
		return -ESTALE;
	}
	struct video_slot *vs = &g.vslots[idx];
	if ((vs->gen & 0xffffu) != gen16) {
		set_err(ERR_CLASS_PROTO, idx);
		return -ESTALE;
	}
	if (is_dmabuf != vs->is_dmabuf || (!vs->is_dmabuf && !vs->mem.p)) {
		set_err(ERR_CLASS_PROTO, idx);
		return -EINVAL;
	}
	if (is_dmabuf && !nv12) {
		set_err(ERR_CLASS_PROTO, idx);
		return -ENOSYS;
	}
	if (!side_ok(bw) || !side_ok(bh) || (nv12 ? (bw | bh) % 2 : (bw % 16 || bh % 32)) || !cw || !ch ||
	    cx + cw > bw || cy + ch > bh || d[2] <= d[0] || d[3] <= d[1] || d[2] > g.cw || d[3] > g.ch) {
		set_err(ERR_CLASS_PROTO, idx);
		return -EINVAL;
	}
	uint64_t need = (uint64_t)bw * bh * 3 / 2;
	if ((uint64_t)vs->size < need) {
		set_err(ERR_CLASS_PROTO, idx);
		return -EINVAL;
	}
	struct mm21 m = {
		.bw = bw, .bh = bh, .cx = cx, .cy = cy, .cw = cw, .ch = ch,
		.flags = ((r->a[0] >> 28) & 1 ? MM_709 : 0) |
			 ((r->a[0] >> 29) & 1 ? MM_FULL : 0) |
			 ((r->a[0] >> 30) & 1 ? MM_NEAREST : 0),
		.nv12 = nv12,
		.src = vs->mem.p,
	};
	int skip_over = (r->a[0] >> 31) & 1;
	return present_video_common(&m, d, ox0, oy0, ox1, oy1, skip_over, vs->is_dmabuf ? vs : NULL);
}

// mm21_render draws the frame in g.mm, crop m, 1:1 into a target of the crop's size and reads it back
// as R, G, B, A into out (crop w * h * 4 bytes); with no out, as many times as times says, and the
// time of that is given (ms): the frame's load, and its drawing alone. For the check and the bench.
static int mm21_render(const struct mm21 *m, uint32_t pw, uint32_t ph, int rot, const float *dst,
		       uint8_t *out, int times, double *load_ms, double *draw_ms)
{
	if (make_offscreen_current())
		return -EIO;
	int err = target(&g.mmc_tex, &g.mmc_fbo, pw, ph);
	if (err)
		return err;
	GLuint prog = mm21_program(m, m->flags & MM_NEAREST ? 4 : 0);
	if (!prog)
		return -EINVAL;
	glDisable(GL_BLEND);
	glBindFramebuffer(GL_FRAMEBUFFER, g.mmc_fbo);
	glViewport(0, 0, pw, ph);
	double tl = 0, td = 0;
	for (int i = 0; i < (times ? times : 1); i++) {
		double t0 = now_ms();
		if ((err = mm21_load(m)))
			return err;
		glFinish();
		double t1 = now_ms();
		glUseProgram(prog);
		glUniform1f(glGetUniformLocation(prog, "panelw"), pw);
		glUniform1f(glGetUniformLocation(prog, "panelh"), ph);
		glUniform1f(glGetUniformLocation(prog, "rotated"), rot);
		// Row 0 of the read-back is the picture's top row.
		glUniform1f(glGetUniformLocation(prog, "flip"), 1);
		mm21_draw(prog, m, dst);
		glFinish();
		tl += t1 - t0, td += now_ms() - t1;
	}
	if (load_ms)
		*load_ms = tl / (times ? times : 1), *draw_ms = td / (times ? times : 1);
	if (out)
		glReadPixels(0, 0, pw, ph, GL_RGBA, GL_UNSIGNED_BYTE, out);
	return glGetError() == GL_NO_ERROR ? 0 : -EIO;
}

static int mm21_check(struct req *r, int *fds, int nv12)
{
	struct mm21 m;
	int err = mm21_args(r->a, &m, nv12);
	if (err)
		return err;
	m.flags = (r->a[3] & 7) | MM_NEAREST; // 1:1, where bilinear chroma would only blur it
	if ((err = shm_take(&g.mmk, &fds[0], (uint64_t)m.bw * m.bh * 3 / 2)) ||
	    (err = shm_take(&g.mm_out, &fds[1], (uint64_t)m.cw * m.ch * 4)))
		return err;
	m.src = g.mmk.p;
	float d[4] = { 0, 0, m.cw, m.ch };
	return mm21_render(&m, m.cw, m.ch, 0, d, g.mm_out.p, 0, NULL, NULL);
}

// nv12_split times the draw of a frame (the load not counted) in variants that tell its fixed cost from what
// the textures and the pixels cost; each is the average of iters draws with a glFinish after each.
static int nv12_split(const struct mm21 *m, uint32_t dw, uint32_t dh, int rot, const float *d, int iters)
{
	uint32_t pw = rot ? dh : dw, ph = rot ? dw : dh;
	if (make_offscreen_current() || target(&g.mmc_tex, &g.mmc_fbo, pw, ph))
		return -EIO;
	GLuint prog = mm21_program(m, m->flags & MM_NEAREST ? 4 : 0);
	int err = prog ? mm21_load(m) : -EINVAL;
	if (err)
		return err;
	glDisable(GL_BLEND);
	glBindFramebuffer(GL_FRAMEBUFFER, g.mmc_fbo);
	glViewport(0, 0, pw, ph);
	// 2x2 textures stand in for the frame's, a frame's coordinates then reading a corner of them
	GLuint ty = texture(), tuv = texture();
	static const uint8_t px[8] = { 90, 120, 150, 180, 128, 128, 128, 128 };
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, ty);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE, 2, 2, 0, GL_LUMINANCE, GL_UNSIGNED_BYTE, px);
	glBindTexture(GL_TEXTURE_2D, tuv);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE_ALPHA, 1, 1, 0, GL_LUMINANCE_ALPHA, GL_UNSIGNED_BYTE, px + 4);
	GLuint real_y = g.nv_ytex, real_uv = g.nv_uvtex;
	float tiny[4] = { 0, 0, 1, 1 };
	// the unturned draw is into a target of the other orientation, the same pixels
	struct { const char *name; int variant; } v[] = { { "frame's textures, as asked", 0 }, { "2x2 textures", 1 },
		{ "frame's textures, no turn (target w x h as the canvas)", 2 }, { "frame's textures, all but 1 pixel cut by the destination", 3 },
		{ "clear only", 4 } };
	for (unsigned i = 0; i < sizeof(v) / sizeof(v[0]); i++) {
		int turn = v[i].variant == 2 ? 0 : rot;
		uint32_t tw = turn ? dh : dw, th = turn ? dw : dh;
		if (tw != pw || th != ph) {
			if (target(&g.mmc_tex, &g.mmc_fbo, tw, th))
				return -EIO;
			glViewport(0, 0, tw, th);
			pw = tw, ph = th;
		}
		g.nv_ytex = v[i].variant == 1 ? ty : real_y, g.nv_uvtex = v[i].variant == 1 ? tuv : real_uv;
		double t = 0;
		for (int k = 0; k < iters; k++) {
			double t0 = now_ms();
			if (v[i].variant == 4) {
				glClearColor(0, 0, 0, 1);
				glClear(GL_COLOR_BUFFER_BIT);
			} else {
				glUseProgram(prog);
				glUniform1f(glGetUniformLocation(prog, "panelw"), tw);
				glUniform1f(glGetUniformLocation(prog, "panelh"), th);
				glUniform1f(glGetUniformLocation(prog, "rotated"), turn);
				glUniform1f(glGetUniformLocation(prog, "flip"), 1);
				nv12_draw(prog, m, v[i].variant == 3 ? tiny : d);
			}
			glFinish();
			t += now_ms() - t0;
		}
		printf("split: %-62s %.2f ms\n", v[i].name, t / iters);
	}
	g.nv_ytex = real_y, g.nv_uvtex = real_uv;
	return glGetError() == GL_NO_ERROR ? 0 : -EIO;
}

// mm21_cli is `techo5-gpu --mm21 check|bench frame.mm21 buf_w buf_h x y w h flags ...`, to try the
// shader on its own, with no echod and nothing drawn on the panel (the GL context has no window):
//	split ... flags dw dh rot [iters]	(--nv12) where a draw's time goes: the same draw with the frame's textures,
//						with 2x2 ones, with no turn, with all but one pixel cut by the destination, and
//						a clear alone
//	check ... flags out.rgba		the crop at 1:1, written as R, G, B, A (compare with tools/gpu/mm21ref.py)
//	bench ... flags dw dh rot iters [out.rgba]	the crop fitted in a canvas of dw x dh (rot 1: on a panel dh x dw
//						turned a quarter), loaded and drawn iters times, the times printed
// `--nv12` is the same for a linear NV12 file of buf_w x buf_h (the crop is inside it).
// flags: 1 BT.709 (else 601), 2 full range, 4 nearest sampling (a check always is).
static int mm21_cli(int argc, char **argv, int nv12)
{
	if (argc < 4)
		goto usage;
	int split = !strcmp(argv[2], "split"), bench = split || !strcmp(argv[2], "bench");
	if (!bench && strcmp(argv[2], "check"))
		goto usage;
	if (argc < (bench ? 14 : 12))
		goto usage;
	uint32_t v[7];
	for (int i = 0; i < 7; i++)
		v[i] = strtoul(argv[4 + i], NULL, 0);
	struct req q = { 0 };
	q.a[0] = v[0] | v[1] << 16, q.a[1] = v[2] | v[3] << 16, q.a[2] = v[4] | v[5] << 16;
	struct mm21 m;
	if (mm21_args(q.a, &m, nv12)) {
		say("a buffer %ux%u (width a multiple of 16, height of 32) and a crop inside it", v[0], v[1]);
		return 1;
	}
	m.flags = v[6] & 7;
	if (!bench)
		m.flags |= MM_NEAREST; // a check is 1:1, where bilinear chroma would only blur it
	FILE *f = fopen(argv[3], "rb");
	size_t need = (size_t)m.bw * m.bh * 3 / 2;
	uint8_t *buf = malloc(need);
	if (!f || !buf || fread(buf, 1, need, f) != need) {
		say("%s: not %zu bytes of frame", argv[3], need);
		return 1;
	}
	fclose(f);
	m.src = buf;
	int err = gl_start();
	if (err) {
		say("no GL: %s", strerror(-err));
		return 1;
	}
	say("%s", g.gpu);
	if (nv12)
		say("nv12 clamp: %s", nv12_clamp_needed(&m) ? "yes (crop is less than the frame)" : "no (crop is the whole frame)");
	if (!bench) {
		uint8_t *out = malloc((size_t)m.cw * m.ch * 4);
		float d[4] = { 0, 0, m.cw, m.ch };
		err = out ? mm21_render(&m, m.cw, m.ch, 0, d, out, 0, NULL, NULL) : -ENOMEM;
		if (!err) {
			f = fopen(argv[11], "wb");
			if (!f || fwrite(out, 1, (size_t)m.cw * m.ch * 4, f) != (size_t)m.cw * m.ch * 4)
				err = -EIO;
			if (f)
				fclose(f);
		}
		if (err)
			say("check failed: %s", strerror(-err));
		return err ? 1 : 0;
	}
	uint32_t dw = strtoul(argv[11], NULL, 0), dh = strtoul(argv[12], NULL, 0);
	int rot = strtoul(argv[13], NULL, 0) & 1, iters = argc > 14 ? atoi(argv[14]) : 30;
	if (!side_ok(dw) || !side_ok(dh) || iters < 1)
		goto usage;
	// Fitted in the canvas, centered, as a player shows it.
	float sc = (float)dw / m.cw < (float)dh / m.ch ? (float)dw / m.cw : (float)dh / m.ch;
	float fw = floorf(m.cw * sc), fh = floorf(m.ch * sc);
	float d[4] = { floorf((dw - fw) / 2), floorf((dh - fh) / 2), 0, 0 };
	d[2] = d[0] + fw, d[3] = d[1] + fh;
	double lm = 0, dm = 0;
	if (split) {
		if (!nv12) {
			say("split is for --nv12");
			return 2;
		}
		return nv12_split(&m, dw, dh, rot, d, iters) ? 1 : 0;
	}
	size_t pn = (size_t)dw * dh * 4;
	uint8_t *pix = argc > 15 ? malloc(pn) : NULL;
	err = mm21_render(&m, rot ? dh : dw, rot ? dw : dh, rot, d, pix, iters, &lm, &dm);
	if (err) {
		say("bench failed: %s", strerror(-err));
		return 1;
	}
	// Read the target once so the work is known to have reached it.
	uint8_t px[4];
	glReadPixels(0, 0, 1, 1, GL_RGBA, GL_UNSIGNED_BYTE, px);
	printf("%s bench %ux%u crop %ux%u -> %ux%u rot %d %s: load %.2f ms, draw %.2f ms (avg of %d, glFinish after each)\n",
	       nv12 ? "nv12" : "mm21", m.bw, m.bh, m.cw, m.ch, (unsigned)fw, (unsigned)fh, rot, m.flags & MM_NEAREST ? "nearest" : "bilinear", lm, dm, iters);
	if (pix && (f = fopen(argv[15], "wb"))) {
		fwrite(pix, 1, pn, f); // the panel's picture, dh x dw when turned
		fclose(f);
	}
	return 0;
usage:
	fprintf(stderr, "usage: %s --mm21|--nv12 check frame.mm21 buf_w buf_h x y w h flags out.rgba\n"
			"       %s --mm21|--nv12 bench frame.mm21 buf_w buf_h x y w h flags dw dh rot [iters [out.rgba]]\n", argv[0], argv[0]);
	return 2;
}

static int blank(int off)
{
	if (!g.open) {
		set_err(ERR_CLASS_DEVICE, 0);
		return -ENODEV;
	}
	if (g.fb >= 0)
		return -ENOSYS; // the framebuffer's panel is echod's to switch, as it was
	if (off) {
		int derr = drm_wait_flip(200);
		if (derr)
			return derr;
	}
	drmModeConnector *conn = drmModeGetConnector(g.drm, g.conn);
	if (!conn) {
		set_err(ERR_CLASS_SCANOUT, 0);
		return -ENODEV;
	}
	int err = -ENOENT;
	for (int i = 0; i < conn->count_props; i++) {
		drmModePropertyRes *p = drmModeGetProperty(g.drm, conn->props[i]);
		if (p && !strcmp(p->name, "DPMS"))
			err = drmModeConnectorSetProperty(g.drm, g.conn, p->prop_id,
							  off ? DRM_MODE_DPMS_OFF : DRM_MODE_DPMS_ON) ? -errno : 0;
		drmModeFreeProperty(p);
	}
	drmModeFreeConnector(conn);
	if (err)
		set_err(ERR_CLASS_SCANOUT, 0);
	return err;
}

// ---- effects ----
static const char *fs_fx_head =
	"precision highp float;\n"
	"varying highp vec2 uv;\n"
	"#ifdef OPAQUE_ITEMS\n"
	"varying highp vec2 fx_pp;\n"
	"#endif\n"
	"uniform sampler2D canvas, t0, t1, t2, t3, t4, t5, t6, t7, t8, t9;\n"
	"uniform vec2 csize;\n"
	"uniform float panelw, panelh, rotated;\n"
	"uniform vec4 p[FX_P_N];\n"
	"uniform float since;\n"
	LIFT_GLSL
	TONE_GLSL
	"vec3 page(vec2 c) { return texture2D(canvas, c / csize).rgb; }\n"
	"#line 1\n";

static const char *fs_pass_tail =
	"\nvoid main() {\n"
	"  gl_FragColor = pass(gl_FragCoord.xy);\n"
	"}\n";

static const char *fs_fx_tail =
	"\nvoid main() {\n"
	"  vec2 pp = vec2(uv.x * panelw, (1.0 - uv.y) * panelh);\n"
	"  vec2 c = rotated > 0.5 ? vec2(pp.y, panelw - pp.x) : pp;\n"
	"  vec3 v = fx(c);\n"
	"#ifdef LIFT\n"
	"  v = lift(v, pp);\n"
	"#endif\n"
	"#ifdef TONE\n"
	"  v = tone(v);\n"
	"#endif\n"
	"  gl_FragColor = vec4(v, 1.0);\n"
	"}\n";

static const char *vs_items_head =
	"precision highp float;\n"
	"attribute vec2 corner;\n"
	"attribute vec4 a0, a1, a2;\n"
	"#ifdef OPAQUE_ITEMS\n"
	"varying highp vec2 fx_pp;\n"
	"#endif\n"
	"uniform vec2 csize;\n"
	"uniform float panelw, panelh, rotated, flip, since;\n"
	"uniform vec4 p[FX_P_N];\n"
	"vec4 at(vec2 c) {\n"
	"  vec2 pp = rotated > 0.5 ? vec2(panelw - c.y, c.x) : c;\n"
	"#ifdef OPAQUE_ITEMS\n"
	"  fx_pp = pp;\n"
	"#endif\n"
	"  return vec4(2.0 * pp.x / panelw - 1.0, flip > 0.5 ? 2.0 * pp.y / panelh - 1.0 : 1.0 - 2.0 * pp.y / panelh, 0.0, 1.0);\n"
	"}\n"
	"#define VERTEX\n"
	"#line 1\n";

static const char *vs_items_tail = "\nvoid main() { item(); }\n";

static const char *fs_items_tail =
	"\nvoid main() {\n"
	"  vec4 c = color();\n"
	"#ifdef LIFT\n"
	"#ifdef OPAQUE_ITEMS\n"
	"  c.rgb = lift(c.rgb, fx_pp);\n"
	"#else\n"
	"  c.rgb *= gain;\n"
	"#endif\n"
	"#endif\n"
	"#ifdef TONE\n"
	"#ifdef OPAQUE_ITEMS\n"
	"  c.rgb = tone(c.rgb);\n"
	"#else\n"
	"  c.rgb = tone_a(c.rgb, c.a);\n"
	"#endif\n"
	"#endif\n"
	"  gl_FragColor = c;\n"
	"}\n";

static int is_ident_char(char c)
{
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_';
}

// scan_fx_params inspects a shader's p[...] references to declare an exact per-program uniform
// vec4 p[N] array instead of unconditionally declaring p[32] on minimum-limit ES 2.0 GPUs.
static uint8_t scan_fx_params(const char *src, int *dynamic_out)
{
	int found = 0, dynamic = 0, max_idx = -1;
	const char *s = src;
	while (*s) {
		if (s[0] == '/' && s[1] == '/') {
			while (*s && *s != '\n')
				s++;
			continue;
		}
		if (s[0] == '/' && s[1] == '*') {
			s += 2;
			while (*s && !(s[0] == '*' && s[1] == '/'))
				s++;
			if (*s)
				s += 2;
			continue;
		}
		if (*s == 'p' && (s == src || (!is_ident_char(s[-1]) && s[-1] != '.'))) {
			const char *q = s + 1;
			while (*q == ' ' || *q == '\t')
				q++;
			if (*q == '[') {
				found = 1;
				q++;
				while (*q == ' ' || *q == '\t')
					q++;
				if (*q >= '0' && *q <= '9') {
					int val = 0;
					while (*q >= '0' && *q <= '9') {
						val = val * 10 + (*q - '0');
						q++;
					}
					while (*q == ' ' || *q == '\t')
						q++;
					if (*q == ']') {
						if (val > max_idx)
							max_idx = val;
					} else {
						dynamic = 1;
					}
				} else {
					dynamic = 1;
				}
			}
		}
		s++;
	}
	if (dynamic_out)
		*dynamic_out = dynamic;
	if (!found)
		return 1;
	if (dynamic) {
		uint32_t max_uni = g.caps.max_frag_uniforms ? g.caps.max_frag_uniforms : 16;
		uint32_t cap = max_uni > 6 ? max_uni - 6 : 1;
		if (cap > FX_PARAMS)
			cap = FX_PARAMS;
		return (uint8_t)cap;
	}
	int need = max_idx + 1;
	if (need < 1)
		need = 1;
	if (need > FX_PARAMS)
		need = FX_PARAMS;
	return (uint8_t)need;
}

static void cache_fx_locs(GLuint prog, struct fx_locs *l, uint8_t max_p)
{
	memset(l, 0, sizeof(*l));
	l->max_p = max_p;
	if (!prog)
		return;
	l->u_canvas  = glGetUniformLocation(prog, "canvas");
	l->u_csize   = glGetUniformLocation(prog, "csize");
	l->u_panelw  = glGetUniformLocation(prog, "panelw");
	l->u_panelh  = glGetUniformLocation(prog, "panelh");
	l->u_rotated = glGetUniformLocation(prog, "rotated");
	l->u_flip    = glGetUniformLocation(prog, "flip");
	l->u_gain    = glGetUniformLocation(prog, "gain");
	l->u_ctm     = glGetUniformLocation(prog, "ctm");
	l->u_ctm_off = glGetUniformLocation(prog, "ctm_off");
	l->u_since   = glGetUniformLocation(prog, "since");
	l->u_p       = glGetUniformLocation(prog, "p");
	l->uses_canvas = l->u_canvas >= 0 ? 1 : 0;
	for (uint32_t i = 0; i < FX_TEXTURES; i++) {
		char name[4] = { 't', (char)('0' + i), 0 };
		l->u_tex[i] = glGetUniformLocation(prog, name);
		if (l->u_tex[i] >= 0)
			l->sampler_mask |= (uint16_t)(1u << i);
	}
}

static GLuint items_program(const char *src, int v, int opaque, uint8_t need_p)
{
	char pdef[64];
	snprintf(pdef, sizeof(pdef), "#define FX_P_N %u\n%s", (unsigned)need_p, opaque ? "#define OPAQUE_ITEMS\n" : "");
	size_t nv = strlen(pdef) + strlen(vs_items_head) + strlen(src) + strlen(vs_items_tail) + 1;
	size_t nf = strlen(pdef) + strlen("#define LIFT\n#define TONE\n") + strlen(fs_fx_head) + strlen(src) + strlen(fs_items_tail) + 1;
	char *vs = malloc(nv), *fs = malloc(nf);
	GLuint p = 0;
	if (vs && fs) {
		snprintf(vs, nv, "%s%s%s%s", pdef, vs_items_head, src, vs_items_tail);
		snprintf(fs, nf, "%s%s%s%s%s%s", pdef, v & V_LIFT ? "#define LIFT\n" : "", v & V_TONE ? "#define TONE\n" : "",
			 fs_fx_head, src, fs_items_tail);
		GLuint a = shader(GL_VERTEX_SHADER, vs), b = shader(GL_FRAGMENT_SHADER, fs);
		if (a && b) {
			p = glCreateProgram();
			glAttachShader(p, a);
			glAttachShader(p, b);
			glBindAttribLocation(p, 0, "corner");
			glBindAttribLocation(p, 1, "a0");
			glBindAttribLocation(p, 2, "a1");
			glBindAttribLocation(p, 3, "a2");
			glLinkProgram(p);
			GLint ok;
			glGetProgramiv(p, GL_LINK_STATUS, &ok);
			if (!ok) {
				glGetProgramInfoLog(p, sizeof(gl_log), NULL, gl_log);
				say("link: %s", gl_log);
				glDeleteProgram(p);
				p = 0;
			}
		}
		glDeleteShader(a);
		glDeleteShader(b);
	}
	free(vs);
	free(fs);
	return p;
}

static int fx_uniforms_fit(uint32_t slot, int v)
{
	uint32_t max_uni = g.caps.max_frag_uniforms ? g.caps.max_frag_uniforms : 16;
	uint32_t overhead = 4 + ((v & V_LIFT) ? 1u : 0u) + ((v & V_TONE) ? 4u : 0u);
	return (uint32_t)g.fx_need_p[slot] + overhead <= max_uni;
}

// fx_program_variant compiles (if needed), caches uniform locations, and returns slot's program.
static GLuint fx_program_variant(uint32_t slot, int v)
{
	if (!g.fx_src[slot] || v < 0 || v >= 4)
		return 0;
	if (!(g.caps.flags & CAP_HIGHP_FRAG)) {
		snprintf(gl_log, sizeof(gl_log), "fragment highp unavailable");
		return 0;
	}
	if (g.fx_pass[slot] == 1)
		v = 0;
	if (!fx_uniforms_fit(slot, v)) {
		snprintf(gl_log, sizeof(gl_log), "fragment uniform budget (%u vec4) exceeded", g.caps.max_frag_uniforms);
		return 0;
	}
	uint8_t need_p = g.fx_need_p[slot] ? g.fx_need_p[slot] : 1;
	if (g.fx_pass[slot] == 2 || g.fx_pass[slot] == 3) {
		if (!g.fx_prog[slot][v]) {
			g.fx_prog[slot][v] = items_program(g.fx_src[slot], v, g.fx_pass[slot] == 3, need_p);
			cache_fx_locs(g.fx_prog[slot][v], &g.fx_locs[slot][v], need_p);
		}
		return g.fx_prog[slot][v];
	}
	if (!g.fx_prog[slot][v]) {
		const char *tail = g.fx_pass[slot] ? fs_pass_tail : fs_fx_tail;
		size_t n = strlen(fs_fx_head) + strlen(g.fx_src[slot]) + strlen(tail) + 1;
		char *src = malloc(n);
		if (!src)
			return 0;
		snprintf(src, n, "%s%s%s", fs_fx_head, g.fx_src[slot], tail);
		char defs[96];
		snprintf(defs, sizeof(defs), "#define FX_P_N %u\n%s%s", (unsigned)need_p,
			 v & V_LIFT ? "#define LIFT\n" : "", v & V_TONE ? "#define TONE\n" : "");
		g.fx_prog[slot][v] = program(vs_quad, defs, src);
		cache_fx_locs(g.fx_prog[slot][v], &g.fx_locs[slot][v], need_p);
		free(src);
	}
	return g.fx_prog[slot][v];
}

static int fx_variant_idx(uint32_t slot)
{
	return g.fx_pass[slot] == 1 ? 0 : (g.gain > 1 ? V_LIFT : 0) | (g.eff_tone_on ? V_TONE : 0);
}

static GLuint fx_program(uint32_t slot)
{
	return fx_program_variant(slot, fx_variant_idx(slot));
}

// fx_current makes GL's context current for work that draws nothing on the panel.
static int fx_current(void)
{
	if (g.open)
		return panel();
	return make_offscreen_current();
}

static int fx_set_program(struct req *r, int *fd, struct rep *out)
{
	uint32_t slot = r->a[0];
	if (slot >= FX_PROGRAMS || *fd < 0) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (!(g.caps.flags & CAP_HIGHP_FRAG)) {
		snprintf(out->text, sizeof(out->text), "fragment highp unavailable");
		set_err(ERR_CLASS_SHADER, slot);
		return -EINVAL;
	}
	off_t size = lseek(*fd, 0, SEEK_END);
	if (size <= 0 || size > 1 << 20) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	char *src = malloc(size + 1);
	if (!src)
		return -ENOMEM;
	ssize_t n = pread(*fd, src, size, 0);
	if (n != size) {
		free(src);
		return -EIO;
	}
	src[size] = 0;
	if (fx_current()) {
		free(src);
		set_err(ERR_CLASS_DEVICE, slot);
		return -EIO;
	}
	for (int v = 0; v < 4; v++) {
		if (g.fx_prog[slot][v]) {
			glDeleteProgram(g.fx_prog[slot][v]);
			g.fx_prog[slot][v] = 0;
		}
		memset(&g.fx_locs[slot][v], 0, sizeof(g.fx_locs[slot][v]));
	}
	free(g.fx_src[slot]);
	g.fx_src[slot] = src;
	g.fx_pass[slot] = r->a[1] <= 3 ? r->a[1] : 0;
	int dyn = 0;
	g.fx_need_p[slot] = scan_fx_params(src, &dyn);
	gl_log[0] = 0;
	if (!fx_program(slot)) {
		snprintf(out->text, sizeof(out->text), "%s", gl_log);
		free(g.fx_src[slot]);
		g.fx_src[slot] = NULL;
		g.fx_need_p[slot] = 0;
		set_err(ERR_CLASS_SHADER, slot);
		return -EINVAL;
	}
	if ((r->a[2] & 1) && g.fx_pass[slot] != 1) {
		for (int v = 0; v < 4; v++)
			fx_program_variant(slot, v);
	}
	return 0;
}

static int fx_alloc_texture(struct req *r)
{
	uint32_t slot = r->a[0], w = r->a[1], h = r->a[2], flags = r->a[3];
	if (slot >= FX_TEXTURES || !side_ok(w) || !side_ok(h)) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (g.caps.max_tex_size && (w > g.caps.max_tex_size || h > g.caps.max_tex_size)) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (fx_current()) {
		set_err(ERR_CLASS_DEVICE, slot);
		return -EIO;
	}
	if (!g.fx_tex[slot])
		g.fx_tex[slot] = texture();
	glGetError();
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.fx_tex[slot]);
	GLint filter = flags & FX_ALLOC_LINEAR ? GL_LINEAR : GL_NEAREST;
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, filter);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, filter);
	if (w != g.fx_w[slot] || h != g.fx_h[slot])
		glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, w, h, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, slot);
		return -ENOMEM;
	}
	g.fx_w[slot] = w, g.fx_h[slot] = h;
	// Drop any old staging memfd previously held for this slot (including 1x1 release) so resident
	// pages and FDs are reclaimed immediately when Go closes its side.
	shm_drop(&g.fx_mem[slot]);
	if (flags & FX_ALLOC_CLEAR) {
		if (!g.fx_fbo)
			glGenFramebuffers(1, &g.fx_fbo);
		glBindFramebuffer(GL_FRAMEBUFFER, g.fx_fbo);
		glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, g.fx_tex[slot], 0);
		if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
			set_err(ERR_CLASS_GL, slot);
			return -EIO;
		}
		glViewport(0, 0, w, h);
		glClearColor(0.0f, 0.0f, 0.0f, 0.0f);
		glClear(GL_COLOR_BUFFER_BIT);
	}
	update_gl_est_bytes();
	return glGetError() == GL_NO_ERROR ? 0 : -EIO;
}

static int fx_set_texture(struct req *r, int *fd)
{
	uint32_t slot = r->a[0], w = r->a[1], h = r->a[2], flags = r->a[3], y0 = r->a[4], y1 = r->a[5];
	if (slot >= FX_TEXTURES || !side_ok(w) || !side_ok(h) || y0 > y1 || y1 > h) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if ((flags & FX_TEX_ROWS_ONLY) && y1 <= y0) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (g.caps.max_tex_size && (w > g.caps.max_tex_size || h > g.caps.max_tex_size)) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	int err = shm_take(&g.fx_mem[slot], fd, (uint64_t)w * h * 4);
	if (err) {
		set_err(ERR_CLASS_PROTO, slot);
		return err;
	}
	if (fx_current()) {
		set_err(ERR_CLASS_DEVICE, slot);
		return -EIO;
	}
	int fresh = !g.fx_tex[slot] || w != g.fx_w[slot] || h != g.fx_h[slot];
	if ((flags & FX_TEX_ROWS_ONLY) && fresh) {
		set_err(ERR_CLASS_PROTO, slot);
		return -ESTALE;
	}
	if (!g.fx_tex[slot])
		g.fx_tex[slot] = texture();
	glGetError();
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.fx_tex[slot]);
	GLint filter = flags & FX_TEX_LINEAR ? GL_LINEAR : GL_NEAREST;
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, filter);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, filter);
	const uint8_t *px = g.fx_mem[slot].p;
	if (fresh) {
		glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, w, h, 0, GL_RGBA, GL_UNSIGNED_BYTE, px);
		g.metrics.upload_bytes += (uint64_t)w * h * 4;
	} else if (y1 == 0) {
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, w, h, GL_RGBA, GL_UNSIGNED_BYTE, px);
		g.metrics.upload_bytes += (uint64_t)w * h * 4;
	} else if (y1 > y0) {
		glTexSubImage2D(GL_TEXTURE_2D, 0, 0, y0, w, y1 - y0, GL_RGBA, GL_UNSIGNED_BYTE, px + (size_t)y0 * w * 4);
		g.metrics.upload_bytes += (uint64_t)w * (y1 - y0) * 4;
	}
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, slot);
		return -EIO;
	}
	g.fx_w[slot] = w, g.fx_h[slot] = h;
	update_gl_est_bytes();
	return 0;
}

static void fx_panel_uniforms(const struct fx_locs *l)
{
	if (l->u_panelw >= 0) glUniform1f(l->u_panelw, (float)g.pw);
	if (l->u_panelh >= 0) glUniform1f(l->u_panelh, (float)g.ph);
	if (l->u_gain >= 0)   glUniform1f(l->u_gain, g.gain);
	if (l->u_flip >= 0)   glUniform1f(l->u_flip, g.fb >= 0 ? 1.0f : 0.0f);
	if (l->u_ctm >= 0)     glUniformMatrix3fv(l->u_ctm, 1, GL_FALSE, g.eff_ctm);
	if (l->u_ctm_off >= 0) {
		float off[3];
		eff_tone_offset(off);
		glUniform3fv(l->u_ctm_off, 1, off);
	}
}

// fx_bind_reads binds only the active texture slots in reads onto compact texture units 0..N
// using cached uniform locations (zero per-frame glGetUniformLocation calls), always restoring
// GL_TEXTURE0 on exit so subsequent single-texture paths (present_frame, canvas_take) never
// bind onto a stale unit.
static int fx_bind_reads(const struct fx_locs *l, uint32_t reads, uint32_t prog_slot)
{
	uint32_t max_units = g.caps.max_tex_units ? g.caps.max_tex_units : 8;
	uint32_t unit = l->uses_canvas ? 1u : 0u;
	uint32_t mask = reads & l->sampler_mask;
	for (uint32_t i = 0; i < FX_TEXTURES; i++) {
		if (!(mask >> i & 1))
			continue;
		if (l->u_tex[i] < 0)
			continue;
		if (unit >= max_units) {
			glActiveTexture(GL_TEXTURE0);
			set_err(ERR_CLASS_SHADER, prog_slot);
			return -EINVAL;
		}
		glActiveTexture(GL_TEXTURE0 + unit);
		glBindTexture(GL_TEXTURE_2D, g.fx_tex[i]);
		glUniform1i(l->u_tex[i], (GLint)unit);
		unit++;
	}
	glActiveTexture(GL_TEXTURE0);
	return 0;
}

static int ensure_fx_ebo(void)
{
	if (g.fx_ebo)
		return 0;
	uint16_t *idx = malloc((size_t)FX_ITEMS * 6 * sizeof(uint16_t));
	if (!idx)
		return -ENOMEM;
	for (uint32_t i = 0; i < FX_ITEMS; i++) {
		uint16_t b = (uint16_t)(i * 4);
		idx[i * 6 + 0] = b + 0;
		idx[i * 6 + 1] = b + 1;
		idx[i * 6 + 2] = b + 2;
		idx[i * 6 + 3] = b + 1;
		idx[i * 6 + 4] = b + 3;
		idx[i * 6 + 5] = b + 2;
	}
	glGenBuffers(1, &g.fx_ebo);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, g.fx_ebo);
	glBufferData(GL_ELEMENT_ARRAY_BUFFER, (GLsizeiptr)(FX_ITEMS * 6 * sizeof(uint16_t)), idx, GL_STATIC_DRAW);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, 0);
	free(idx);
	return glGetError() == GL_NO_ERROR ? 0 : -EIO;
}

static int upload_fx_vbo(uint32_t set, const float *src, uint32_t count)
{
	if (!count) {
		g.fx_vbo_count[set] = 0;
		return 0;
	}
	size_t need_floats = (size_t)count * 4 * 14;
	if (need_floats > g.fx_vscratch_cap) {
		float *nv = realloc(g.fx_vscratch, need_floats * sizeof(float));
		if (!nv)
			return -ENOMEM;
		g.fx_vscratch = nv;
		g.fx_vscratch_cap = need_floats;
	}
	static const float corners[4][2] = { { 0, 0 }, { 1, 0 }, { 0, 1 }, { 1, 1 } };
	float *v = g.fx_vscratch;
	for (uint32_t i = 0; i < count; i++) {
		const float *in = src + (size_t)i * 12;
		for (int c = 0; c < 4; c++) {
			float *o = v + ((size_t)i * 4 + c) * 14;
			o[0] = corners[c][0], o[1] = corners[c][1];
			memcpy(o + 2, in, 12 * sizeof(float));
		}
	}
	if (!g.fx_vbo[set])
		glGenBuffers(1, &g.fx_vbo[set]);
	glGetError();
	glBindBuffer(GL_ARRAY_BUFFER, g.fx_vbo[set]);
	GLsizeiptr bytes = (GLsizeiptr)(need_floats * sizeof(float));
	int grew = count > g.fx_vbo_cap[set];
	if (!grew) {
		glBufferSubData(GL_ARRAY_BUFFER, 0, bytes, v);
	} else {
		glBufferData(GL_ARRAY_BUFFER, bytes, v, GL_DYNAMIC_DRAW);
	}
	glBindBuffer(GL_ARRAY_BUFFER, 0);
	if (glGetError() != GL_NO_ERROR)
		return -EIO;
	if (grew)
		g.fx_vbo_cap[set] = count;
	g.fx_vbo_count[set] = count;
	return 0;
}

// fx_draw_with draws prog using cached uniform locations and a shared frame timestamp `since`.
static int fx_draw_with(GLuint prog, uint32_t prog_slot, const struct fx_locs *l, uint32_t reads, uint32_t n, const float *params, float since)
{
	glUseProgram(prog);
	int err = fx_bind_reads(l, reads, prog_slot);
	if (err)
		return err;
	if (l->uses_canvas) {
		canvas_set_filter(1);
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, g.canvas_tex);
		glUniform1i(l->u_canvas, 0);
	}
	if (l->u_csize >= 0) glUniform2f(l->u_csize, (float)g.cw, (float)g.ch);
	if (l->u_since >= 0) glUniform1f(l->u_since, since);
	if (n && l->u_p >= 0) {
		uint32_t cnt = n > l->max_p ? l->max_p : n;
		glUniform4fv(l->u_p, (GLsizei)cnt, params);
	}
	quad();
	return 0;
}

// fx_items_draw_to lays a set of items over the panel (to_tex == 0) or an FBO pass texture
// (to_tex != 0), sharing the single frame timestamp `since` and 4-vertex static EBO.
static int fx_items_draw_to(const struct fx_items *it, int to_tex, float since)
{
	int v = to_tex ? 0 : fx_variant_idx(it->slot);
	GLuint prog = fx_program_variant(it->slot, v);
	if (!prog || it->set >= FX_ITEMSETS || (!g.fx_vbo[it->set] && it->count > 0)) {
		set_err(ERR_CLASS_SHADER, it->slot);
		return -EINVAL;
	}
	uint32_t count = it->count < g.fx_vbo_count[it->set] ? it->count : g.fx_vbo_count[it->set];
	if (!count)
		return 0;
	if (ensure_fx_ebo()) {
		set_err(ERR_CLASS_GL, it->slot);
		return -EIO;
	}
	const struct fx_locs *l = &g.fx_locs[it->slot][v];
	glUseProgram(prog);
	if (to_tex) {
		if (l->u_rotated >= 0) glUniform1f(l->u_rotated, 0.0f);
		if (l->u_panelw >= 0)  glUniform1f(l->u_panelw, (float)g.cw);
		if (l->u_panelh >= 0)  glUniform1f(l->u_panelh, (float)g.ch);
		if (l->u_flip >= 0)    glUniform1f(l->u_flip, 1.0f);
		if (l->u_gain >= 0)    glUniform1f(l->u_gain, 1.0f);
	} else {
		if (l->u_rotated >= 0) glUniform1f(l->u_rotated, (float)g.rotated);
		fx_panel_uniforms(l);
	}
	int berr = fx_bind_reads(l, it->reads, it->slot);
	if (berr)
		return berr;
	glEnable(GL_BLEND);
	glBlendFunc(GL_ONE, GL_ONE_MINUS_SRC_ALPHA);
	glBindBuffer(GL_ARRAY_BUFFER, g.fx_vbo[it->set]);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, g.fx_ebo);
	const GLsizei stride = 14 * sizeof(float);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, stride, (void *)0);
	for (int a = 1; a <= 3; a++) {
		glVertexAttribPointer(a, 4, GL_FLOAT, GL_FALSE, stride, (void *)(uintptr_t)((2 + 4 * (a - 1)) * sizeof(float)));
		glEnableVertexAttribArray(a);
	}
	glEnableVertexAttribArray(0);
	if (l->uses_canvas) {
		canvas_set_filter(1);
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, g.canvas_tex);
		glUniform1i(l->u_canvas, 0);
	}
	if (l->u_csize >= 0) glUniform2f(l->u_csize, (float)g.cw, (float)g.ch);
	if (l->u_since >= 0) glUniform1f(l->u_since, since);
	if (it->n && l->u_p >= 0) {
		uint32_t cnt = it->n > l->max_p ? l->max_p : it->n;
		glUniform4fv(l->u_p, (GLsizei)cnt, it->p);
	}
	glDrawElements(GL_TRIANGLES, (GLsizei)(count * 6), GL_UNSIGNED_SHORT, 0);
	for (int a = 1; a <= 3; a++)
		glDisableVertexAttribArray(a);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, 0);
	glBindBuffer(GL_ARRAY_BUFFER, 0);
	glDisable(GL_BLEND);
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, it->slot);
		return -EIO;
	}
	return 0;
}

static int fx_items_take(struct req *r, int *fds)
{
	uint32_t slot = r->a[0], count = r->a[1], n = r->a[2], reads = r->a[3], set = r->a[4], has = r->a[5];
	if (!g.open) {
		set_err(ERR_CLASS_DEVICE, slot);
		return -ENODEV;
	}
	if (slot >= FX_PROGRAMS || !g.fx_src[slot] || (g.fx_pass[slot] != 2 && g.fx_pass[slot] != 3) ||
	    count > FX_ITEMS || n > FX_PARAMS || reads >> FX_TEXTURES || set >= FX_ITEMSETS) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (g.fx_niasked >= FX_ITEMSETS) {
		set_err(ERR_CLASS_PROTO, slot);
		return -ENOSPC;
	}
	for (int i = 0; i < g.fx_niasked; i++) {
		if (g.fx_iasked[i].set == set) {
			set_err(ERR_CLASS_PROTO, slot);
			return -EINVAL;
		}
	}
	for (uint32_t i = 0; i < FX_TEXTURES; i++)
		if ((reads >> i & 1) && !g.fx_tex[i]) {
			set_err(ERR_CLASS_PROTO, slot);
			return -EINVAL;
		}
	int k = 0, err = 0;
	int none = -1;
	int *items = has & 1 ? &fds[k++] : &none;
	if (count && (err = shm_take(&g.fx_imem[set], items, (uint64_t)count * 12 * sizeof(float)))) {
		set_err(ERR_CLASS_PROTO, slot);
		return err;
	}
	int *params = has & 2 ? &fds[k] : &none;
	if (n && (err = shm_take(&g.fx_params, params, (uint64_t)n * 4 * sizeof(float)))) {
		set_err(ERR_CLASS_PROTO, slot);
		return err;
	}
	if (fx_current()) {
		set_err(ERR_CLASS_DEVICE, slot);
		return -EIO;
	}
	if ((err = upload_fx_vbo(set, g.fx_imem[set].p, count))) {
		set_err(ERR_CLASS_GL, slot);
		return err;
	}
	struct fx_items it = { .slot = slot, .n = n, .reads = reads, .set = set, .count = count };
	if (n)
		memcpy(it.p, g.fx_params.p, (size_t)n * 4 * sizeof(float));
	g.fx_iasked[g.fx_niasked++] = it;
	return 0;
}

static int fx_draw_at(float since, int sync_wait)
{
	double t0 = now_ms();
	if (panel()) {
		set_err(ERR_CLASS_DEVICE, g.fx_slot);
		return -EIO;
	}
	int v = fx_variant_idx(g.fx_slot);
	GLuint prog = fx_program_variant(g.fx_slot, v);
	if (!prog || g.fx_pass[g.fx_slot]) {
		set_err(ERR_CLASS_SHADER, g.fx_slot);
		return -EINVAL;
	}
	glGetError();
	const struct fx_locs *l = &g.fx_locs[g.fx_slot][v];
	glUseProgram(prog);
	if (l->u_rotated >= 0) glUniform1f(l->u_rotated, (float)g.rotated);
	fx_panel_uniforms(l);
	int err = fx_draw_with(prog, g.fx_slot, l, g.fx_reads, g.fx_n, g.fx_p, since);
	if (err)
		return err;
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, g.fx_slot);
		return -EIO;
	}
	for (int i = 0; i < g.fx_nitems; i++) {
		err = fx_items_draw_to(&g.fx_items[i], 0, since);
		if (err)
			return err;
	}
	err = show_ex(sync_wait);
	double done = now_ms();
	double dt = done - t0;
	g.fx_last_done_ms = done;
	g.fx_last_dur_ms = dt;
	double period = 1000.0 / (g.caps.refresh_hz ? g.caps.refresh_hz : 60);
	if (dt > 0 && dt < period * 0.5)
		g.fx_lead_ms = g.fx_lead_ms > 0 ? g.fx_lead_ms * 0.7 + dt * 0.3 : dt;
	return err;
}

// fx_draw draws the frame in hand with a single shared timestamp and shows it.
static int fx_draw_ex(int sync_wait)
{
	float since = (float)((now_ms() - g.fx_t0) / 1000.0);
	return fx_draw_at(since, sync_wait);
}

static int fx_draw_later(void)
{
	return fx_draw_ex(0);
}

// fx_pass_again draws a pass using cached locations, skipping scissor on full-target passes.
static int fx_pass_again(const struct fx_pass *ps, float since)
{
	GLuint prog = fx_program_variant(ps->slot, 0);
	if (!prog || !g.fx_tex[ps->to]) {
		set_err(ERR_CLASS_SHADER, ps->slot);
		return -EINVAL;
	}
	if (!g.fx_fbo)
		glGenFramebuffers(1, &g.fx_fbo);
	glBindFramebuffer(GL_FRAMEBUFFER, g.fx_fbo);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, g.fx_tex[ps->to], 0);
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		set_err(ERR_CLASS_GL, ps->slot);
		return -EIO;
	}
	uint32_t tw = g.fx_w[ps->to], th = g.fx_h[ps->to];
	glViewport(0, 0, tw, th);
	glDisable(GL_BLEND);
	const struct fx_locs *l = &g.fx_locs[ps->slot][0];
	glUseProgram(prog);
	if (l->u_flip >= 0) glUniform1f(l->u_flip, 0.0f);
	int full = ps->x0 == 0 && ps->y0 == 0 && ps->x1 == tw && ps->y1 == th;
	if (full) {
		glDisable(GL_SCISSOR_TEST);
		glClearColor(0.0f, 0.0f, 0.0f, 0.0f);
		glClear(GL_COLOR_BUFFER_BIT);
	} else {
		glEnable(GL_SCISSOR_TEST);
		glScissor(ps->x0, ps->y0, ps->x1 - ps->x0, ps->y1 - ps->y0);
	}
	int err = fx_draw_with(prog, ps->slot, l, ps->reads, ps->n, ps->p, since);
	if (!full)
		glDisable(GL_SCISSOR_TEST);
	if (err)
		return err;
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, ps->slot);
		return -EIO;
	}
	return 0;
}

static int fx_pass_draw(struct req *r, int *fd)
{
	uint32_t slot = r->a[0], to = r->a[1], raw_n = r->a[2], reads = r->a[3];
	uint32_t n = raw_n & FX_PASS_N_MASK;
	int oneshot = (raw_n & FX_PASS_ONESHOT) != 0;
	int with_items = (raw_n & FX_PASS_ITEMS) != 0;
	int no_base = with_items && slot == 0xffffffffu;
	if (!g.open) {
		if (with_items)
			g.fx_niasked = 0;
		set_err(ERR_CLASS_DEVICE, slot);
		return -ENODEV;
	}
	if (to >= FX_TEXTURES || !g.fx_tex[to] || (reads >> to & 1) || n > FX_PARAMS || reads >> FX_TEXTURES) {
		if (with_items)
			g.fx_niasked = 0;
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (!no_base && (slot >= FX_PROGRAMS || !g.fx_src[slot] || g.fx_pass[slot] != 1)) {
		if (with_items)
			g.fx_niasked = 0;
		set_err(ERR_CLASS_SHADER, slot);
		return -EINVAL;
	}
	if (with_items) {
		for (int i = 0; i < g.fx_niasked; i++)
			if ((g.fx_iasked[i].reads >> to) & 1) {
				g.fx_niasked = 0;
				set_err(ERR_CLASS_PROTO, slot);
				return -EINVAL;
			}
	}
	for (uint32_t i = 0; i < FX_TEXTURES; i++)
		if ((reads >> i & 1) && !g.fx_tex[i]) {
			if (with_items)
				g.fx_niasked = 0;
			set_err(ERR_CLASS_PROTO, slot);
			return -EINVAL;
		}
	uint32_t w = g.fx_w[to], h = g.fx_h[to];
	uint32_t x0 = r->a[4] & 0xffff, y0 = r->a[4] >> 16, x1 = r->a[5] & 0xffff, y1 = r->a[5] >> 16;
	if (!r->a[5])
		x0 = y0 = 0, x1 = w, y1 = h;
	if (x0 >= x1 || y0 >= y1 || x1 > w || y1 > h) {
		if (with_items)
			g.fx_niasked = 0;
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	int err = n ? shm_take(&g.fx_params, fd, (uint64_t)n * 4 * sizeof(float)) : 0;
	if (err) {
		if (with_items)
			g.fx_niasked = 0;
		set_err(ERR_CLASS_PROTO, slot);
		return err;
	}
	if (fx_current()) {
		if (with_items)
			g.fx_niasked = 0;
		set_err(ERR_CLASS_DEVICE, slot);
		return -EIO;
	}
	if (!g.fx_nasked)
		g.fx_t0 = now_ms();
	float since = (float)((now_ms() - g.fx_t0) / 1000.0);
	int full = x0 == 0 && y0 == 0 && x1 == w && y1 == h;
	if (!no_base) {
		struct fx_pass ps = { .slot = slot, .to = to, .n = n, .reads = reads, .x0 = x0, .y0 = y0, .x1 = x1, .y1 = y1 };
		if (n)
			memcpy(ps.p, g.fx_params.p, (size_t)n * 4 * sizeof(float));
		if (!oneshot && !with_items) {
			if (g.fx_nasked < FX_PASSES)
				g.fx_asked[g.fx_nasked] = ps;
			g.fx_nasked++;
		}
		err = fx_pass_again(&ps, since);
		if (err) {
			if (with_items)
				g.fx_niasked = 0;
			return err;
		}
	} else {
		if (!g.fx_fbo)
			glGenFramebuffers(1, &g.fx_fbo);
		glBindFramebuffer(GL_FRAMEBUFFER, g.fx_fbo);
		glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, g.fx_tex[to], 0);
		if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
			if (with_items)
				g.fx_niasked = 0;
			set_err(ERR_CLASS_GL, to);
			return -EIO;
		}
		glViewport(0, 0, w, h);
		if (!full) {
			glEnable(GL_SCISSOR_TEST);
			glScissor(x0, y0, x1 - x0, y1 - y0);
		}
		glClearColor(0.0f, 0.0f, 0.0f, 0.0f);
		glClear(GL_COLOR_BUFFER_BIT);
		if (!full)
			glDisable(GL_SCISSOR_TEST);
	}
	if (with_items) {
		glBindFramebuffer(GL_FRAMEBUFFER, g.fx_fbo);
		glViewport(0, 0, w, h);
		if (!full) {
			glEnable(GL_SCISSOR_TEST);
			glScissor(x0, y0, x1 - x0, y1 - y0);
		}
		for (int i = 0; i < g.fx_niasked && !err; i++)
			err = fx_items_draw_to(&g.fx_iasked[i], 1, since);
		if (!full)
			glDisable(GL_SCISSOR_TEST);
		g.fx_niasked = 0;
		if (err)
			return err;
	}
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, to);
		return -EIO;
	}
	return 0;
}

static int fx_present(struct req *r, int *fd)
{
	uint32_t flags = r->a[0], slot = r->a[1], n = r->a[2], reads = r->a[3];
	if (!g.open) {
		set_err(ERR_CLASS_DEVICE, slot);
		return -ENODEV;
	}
	if (n > FX_PARAMS || reads >> FX_TEXTURES) {
		set_err(ERR_CLASS_PROTO, slot);
		return -EINVAL;
	}
	if (slot >= FX_PROGRAMS || !g.fx_src[slot] || g.fx_pass[slot]) {
		set_err(ERR_CLASS_SHADER, slot);
		return -EINVAL;
	}
	for (uint32_t i = 0; i < FX_TEXTURES; i++)
		if ((reads >> i & 1) && !g.fx_tex[i]) {
			set_err(ERR_CLASS_PROTO, slot);
			return -EINVAL;
		}
	int err = n ? shm_take(&g.fx_params, fd, (uint64_t)n * 4 * sizeof(float)) : 0;
	if (err) {
		set_err(ERR_CLASS_PROTO, slot);
		return err;
	}
	if (panel()) {
		set_err(ERR_CLASS_DEVICE, slot);
		return -EIO;
	}
	if (!(flags & 1)) {
		if ((err = canvas_take()))
			return err;
	}
	if (n)
		memcpy(g.fx_p, g.fx_params.p, (size_t)n * 4 * sizeof(float));
	g.fx_slot = slot, g.fx_n = n, g.fx_reads = reads;
	g.fx_op = OP_FX_PRESENT;
	g.fx_serial = g.cur_serial;
	g.canvas_shown = 0;
	g.fx_shown = 1;
	g.fx_npasses = g.fx_nasked <= FX_PASSES ? g.fx_nasked : 0;
	memcpy(g.fx_passes, g.fx_asked, sizeof(g.fx_asked[0]) * g.fx_npasses);
	int moves = r->a[4] && g.fx_nasked <= FX_PASSES;
	g.fx_nasked = 0;
	g.fx_nitems = g.fx_niasked;
	memcpy(g.fx_items, g.fx_iasked, sizeof(g.fx_iasked[0]) * g.fx_nitems);
	g.fx_niasked = 0;
	if (!g.fx_npasses)
		g.fx_t0 = now_ms();
	g.fx_every = moves ? r->a[4] : 0;
	g.fx_until = g.fx_t0 + r->a[5];
	g.fx_next_ms = g.fx_t0 + g.fx_every;
	if (g.fb >= 0 && (flags & 2)) {
		later = fx_draw_later;
		g.later_op = OP_FX_PRESENT;
		g.later_serial = g.fx_serial;
		return 0;
	}
	err = fx_draw_ex((flags & 2) == 0);
	if (err) {
		g.fx_every = 0;
		g.fx_shown = 0;
	}
	return err;
}

// fx_frame_submit atomically validates and presents a complete FX frame (base + 0..4 item sets +
// optional dirty-band canvas upload) from one shared memfd, leaving helper state untouched if
// validation fails.
static int fx_frame_submit(struct req *r, int *fd, struct rep *out)
{
	uint32_t serial = r->a[0], frame_bytes = r->a[1];
	g.cur_serial = serial;
	if (!g.open) {
		set_err(ERR_CLASS_DEVICE, 0);
		return -ENODEV;
	}
	if (frame_bytes < sizeof(struct fx_frame_wire)) {
		set_err(ERR_CLASS_PROTO, 0);
		return -EINVAL;
	}
	int err = shm_take(&g.fx_frame_mem, fd, frame_bytes);
	if (err) {
		set_err(ERR_CLASS_PROTO, 0);
		return err;
	}
	const struct fx_frame_wire *fw = (const struct fx_frame_wire *)g.fx_frame_mem.p;
	if (fw->magic != FX_FRAME_MAGIC || fw->serial != serial || fw->num_sets > FX_ITEMSETS ||
	    fw->base_nparams > FX_PARAMS || (fw->base_reads >> FX_TEXTURES)) {
		set_err(ERR_CLASS_PROTO, fw->base_slot);
		return -EINVAL;
	}
	if (fw->base_slot >= FX_PROGRAMS || !g.fx_src[fw->base_slot] || g.fx_pass[fw->base_slot]) {
		set_err(ERR_CLASS_SHADER, fw->base_slot);
		return -EINVAL;
	}
	for (uint32_t i = 0; i < FX_TEXTURES; i++)
		if ((fw->base_reads >> i & 1) && !g.fx_tex[i]) {
			set_err(ERR_CLASS_PROTO, fw->base_slot);
			return -EINVAL;
		}
	uint32_t seen_sets = 0;
	uint32_t resolved_count[FX_ITEMSETS] = { 0 };
	for (uint32_t s = 0; s < fw->num_sets; s++) {
		const struct fx_frame_set_wire *sw = &fw->sets[s];
		if (sw->count > FX_ITEMS || sw->nparams > FX_PARAMS || (sw->reads >> FX_TEXTURES) || sw->set_idx >= FX_ITEMSETS) {
			set_err(ERR_CLASS_PROTO, sw->slot);
			return -EINVAL;
		}
		if (sw->slot >= FX_PROGRAMS || !g.fx_src[sw->slot] || (g.fx_pass[sw->slot] != 2 && g.fx_pass[sw->slot] != 3)) {
			set_err(ERR_CLASS_SHADER, sw->slot);
			return -EINVAL;
		}
		if (seen_sets & (1u << sw->set_idx)) {
			set_err(ERR_CLASS_PROTO, sw->slot);
			return -EINVAL;
		}
		seen_sets |= 1u << sw->set_idx;
		for (uint32_t i = 0; i < FX_TEXTURES; i++)
			if ((sw->reads >> i & 1) && !g.fx_tex[i]) {
				set_err(ERR_CLASS_PROTO, sw->slot);
				return -EINVAL;
			}
		if (sw->flags & FX_FRAME_SET_UPLOAD) {
			if (sw->count > 0) {
				uint64_t end = (uint64_t)sw->items_off + (uint64_t)sw->count * 12 * sizeof(float);
				if (sw->items_off < sizeof(struct fx_frame_wire) || end > frame_bytes || (sw->items_off & 3)) {
					set_err(ERR_CLASS_PROTO, sw->slot);
					return -EINVAL;
				}
			}
			resolved_count[s] = sw->count;
		} else {
			// ReuseVBO: require an already-populated VBO for this set; count==0 reuses full stored count.
			if (!g.fx_vbo[sw->set_idx] || g.fx_vbo_count[sw->set_idx] == 0) {
				set_err(ERR_CLASS_PROTO, sw->slot);
				return -ESTALE;
			}
			uint32_t cnt = sw->count ? sw->count : g.fx_vbo_count[sw->set_idx];
			if (cnt > g.fx_vbo_count[sw->set_idx])
				cnt = g.fx_vbo_count[sw->set_idx];
			resolved_count[s] = cnt;
		}
	}
	if (panel()) {
		set_err(ERR_CLASS_DEVICE, fw->base_slot);
		return -EIO;
	}
	// Upload all VBOs before mutating live frame state.
	for (uint32_t s = 0; s < fw->num_sets; s++) {
		const struct fx_frame_set_wire *sw = &fw->sets[s];
		if (sw->flags & FX_FRAME_SET_UPLOAD) {
			const float *src = sw->count ? (const float *)((const uint8_t *)g.fx_frame_mem.p + sw->items_off) : NULL;
			if ((err = upload_fx_vbo(sw->set_idx, src, sw->count))) {
				set_err(ERR_CLASS_GL, sw->slot);
				return err;
			}
		}
	}
	if (!(fw->flags & FX_FRAME_SKIP_CANVAS)) {
		if (fw->flags & FX_FRAME_CANVAS_BAND)
			err = canvas_take_rows(fw->dirty_y0, fw->dirty_y1);
		else
			err = canvas_take();
		if (err)
			return err;
	}
	if (fw->base_nparams)
		memcpy(g.fx_p, fw->base_params, (size_t)fw->base_nparams * 4 * sizeof(float));
	g.fx_slot = fw->base_slot;
	g.fx_n = fw->base_nparams;
	g.fx_reads = fw->base_reads;
	g.fx_op = OP_FX_FRAME;
	g.fx_serial = serial;
	g.canvas_shown = 0;
	g.fx_shown = 1;
	g.fx_npasses = g.fx_nasked <= FX_PASSES ? g.fx_nasked : 0;
	memcpy(g.fx_passes, g.fx_asked, sizeof(g.fx_asked[0]) * g.fx_npasses);
	g.fx_nasked = 0;
	g.fx_niasked = 0;
	g.fx_nitems = (int)fw->num_sets;
	for (uint32_t s = 0; s < fw->num_sets; s++) {
		const struct fx_frame_set_wire *sw = &fw->sets[s];
		struct fx_items it = { .slot = sw->slot, .n = sw->nparams, .reads = sw->reads, .set = sw->set_idx, .count = resolved_count[s] };
		if (sw->nparams)
			memcpy(it.p, sw->params, (size_t)sw->nparams * 4 * sizeof(float));
		g.fx_items[s] = it;
	}
	if (!g.fx_npasses)
		g.fx_t0 = now_ms();
	g.fx_every = fw->every_ms;
	g.fx_until = g.fx_t0 + fw->until_ms;
	g.fx_next_ms = g.fx_t0 + g.fx_every;
	if (g.fb >= 0 && (fw->flags & FX_FRAME_AHEAD)) {
		later = fx_draw_later;
		g.later_op = OP_FX_FRAME;
		g.later_serial = serial;
		out->a[0] = serial;
		out->a[1] = (uint32_t)g.metrics.flip_seq;
		out->a[2] = g.metrics.flip_interval_us;
		return 0;
	}
	err = fx_draw_ex((fw->flags & FX_FRAME_AHEAD) == 0);
	if (err) {
		g.fx_every = 0;
		g.fx_shown = 0;
		return err;
	}
	out->a[0] = serial;
	out->a[1] = (uint32_t)g.metrics.flip_seq;
	out->a[2] = g.metrics.flip_interval_us;
	return 0;
}

// fx_again_ex draws the frame in hand again with one shared timestamp across passes and items.
static int fx_again_ex(int sync_wait)
{
	if (fx_current()) {
		set_err(ERR_CLASS_DEVICE, g.fx_slot);
		return -EIO;
	}
	float since = (float)((now_ms() - g.fx_t0) / 1000.0);
	for (int i = 0; i < g.fx_npasses; i++) {
		int err = fx_pass_again(&g.fx_passes[i], since);
		if (err)
			return err;
	}
	int err = fx_draw_at(since, sync_wait);
	if (!err && g.fx_every > 0) {
		// Always advance past now_ms() + fx_lead_ms so an early sub-refresh completion cannot
		// leave the same deadline immediately due again.
		double target = now_ms() + g.fx_lead_ms;
		if (g.fx_next_ms <= target) {
			double steps = floor((target - g.fx_next_ms) / g.fx_every) + 1.0;
			g.fx_next_ms += steps * g.fx_every;
		}
	}
	return err;
}

// Refresh-aware self-timing scheduler:
// - Panel-rate animations (fx_every <= period + 1 ms): on DRM wait for flip completion; on fbdev
//   spin-guard ONLY when the previous draw completed faster than half a refresh (non-blocking
//   fbdev), so blocking vblank fb_show() stays at full 60 Hz instead of halving to 30 Hz.
// - Sub-refresh animations: target absolute deadline minus smoothed render lead.
static int fx_wait(void)
{
	if (!g.fx_every)
		return -1;
	double t = now_ms();
	if (t >= g.fx_until) {
		g.fx_every = 0;
		return -1;
	}
	if (g.drm >= 0 && g.flip_pending) {
		// Never re-trigger self-redraw while a DRM flip is pending (or timed out).
		if (g.flip_timed_out)
			return -1;
		double left = g.flip_deadline_ms - t;
		return left > 0 ? (int)(left + 0.999) : 1;
	}
	double period = 1000.0 / (g.caps.refresh_hz ? g.caps.refresh_hz : 60);
	if (!g.fb_test && g.fx_every <= period + 1.0) {
		if (g.fb >= 0 && g.fx_last_dur_ms > 0 && g.fx_last_dur_ms < period * 0.5) {
			double since_last = t - g.fx_last_done_ms;
			if (since_last >= 0 && since_last < period - g.fx_last_dur_ms)
				return (int)(period - g.fx_last_dur_ms - since_last + 0.999);
		}
		return 0;
	}
	double wake = g.fx_next_ms - g.fx_lead_ms;
	if (wake <= t)
		return 0;
	return (int)(wake - t + 0.999);
}

// ---- the framebuffer's panel ----
//
// The 1st gen Show 5's kernel is Amazon's 4.9, with no DRM: its GPU is behind Arm's kbase driver
// (which Mesa's panfrost drives through its kbase backend, tools/linux/patches/mesa) and its panel is
// /dev/fb0, three pages that echod writes and pans between when it draws on the cores. Here the GPU
// draws the panel's pixels into a picture in shared memory, a memfd given to GL as an EGL image, which
// that backend has the GPU write where it is; the finished picture is copied to the page not on show,
// about a millisecond for the Show 5's 480x960, and panned to, which waits for the panel's refresh. A
// video frame is given to GL the same
// way, so the GPU reads it where echod wrote it: echod writes the next one only once this has
// answered, with the frame on the panel. The canvas is uploaded (canvas_take says why).
//
// Should the driver not take a memfd as an image, each falls back on its own to what works anywhere:
// the frame is uploaded, and the page is read back with glReadPixels (slowly).

#define FOURCC(a, b, c, d) ((uint32_t)(a) | (uint32_t)(b) << 8 | (uint32_t)(c) << 16 | (uint32_t)(d) << 24)

// image_of is an EGL image of the w x h pixels in fd, four bytes each (B, G, R, A when bgra, else R, G,
// B, A), for the GPU to use where they are. EGL_NO_IMAGE_KHR where that cannot be: a driver that takes
// only dma-bufs, or pixels that do not fill whole pages.
static EGLImageKHR image_of(int fd, uint32_t w, uint32_t h, int bgra)
{
	const char *ext = eglQueryString(g.dpy, EGL_EXTENSIONS);
	if (fd < 0 || !create_image || !image_texture || !ext || !strstr(ext, "EGL_EXT_image_dma_buf_import") ||
	    (uint64_t)w * h * 4 % (uint64_t)sysconf(_SC_PAGESIZE))
		return EGL_NO_IMAGE_KHR;
	const EGLint attrs[] = {
		EGL_WIDTH, (EGLint)w, EGL_HEIGHT, (EGLint)h,
		EGL_LINUX_DRM_FOURCC_EXT, (EGLint)(bgra ? FOURCC('A', 'R', '2', '4') : FOURCC('A', 'B', '2', '4')),
		EGL_DMA_BUF_PLANE0_FD_EXT, fd,
		EGL_DMA_BUF_PLANE0_OFFSET_EXT, 0,
		EGL_DMA_BUF_PLANE0_PITCH_EXT, (EGLint)(w * 4),
		EGL_NONE };
	return create_image(g.dpy, EGL_NO_CONTEXT, EGL_LINUX_DMA_BUF_EXT, NULL, attrs);
}

// fb_test is TECHO5_GPU_FB_TEST=WxH:file, for tests: the file stands in for the framebuffer, a panel
// of W x H with as many pages as the file holds, bytes B, G, R, A, and showing a page is nothing
// more than having written it. With it the whole of this path runs anywhere GL does, on a software
// renderer too.
static int fb_test(const char *spec)
{
	unsigned w = 0, h = 0;
	int at = 0;
	if (sscanf(spec, "%ux%u:%n", &w, &h, &at) < 2 || !at || !side_ok(w) || !side_ok(h))
		return -EINVAL;
	int fd = open(spec + at, O_RDWR | O_CLOEXEC);
	if (fd < 0)
		return -errno;
	size_t page = (size_t)w * h * 4;
	off_t size = lseek(fd, 0, SEEK_END);
	if (size < (off_t)page) {
		close(fd);
		return -EINVAL;
	}
	void *mem = mmap(NULL, size - size % page, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	if (mem == MAP_FAILED) {
		close(fd);
		return -ENOMEM;
	}
	g.fb = fd, g.fb_mem = mem, g.fb_size = size - size % page, g.fb_test = 1;
	g.fb_line = w * 4, g.fb_pages = size / page, g.fb_bgra = 1;
	g.pw = w, g.ph = h;
	return 0;
}

// fb_start opens the framebuffer and maps its pages: 32 bits a pixel, bytes B, G, R, A or R, G, B, A.
// On MediaTek MT8163 kernels (/proc/gpufreq/gpufreq_opp_dump has 520, 416, and 299 MHz, all at
// 1150 mV), frequency follows utilization from Arm's proprietary driver so Mesa/Panfrost stays at
// the lowest OPP. By default we boost to the top OPP during active animation/scroll bursts and drop
// back to the lowest OPP + kernel control after 600 ms idle (thermal/power limits still apply, and
// an idle GPU powers off). TECHO5_GPU_CLOCK=max pins high continuously (for benches),
// TECHO5_GPU_CLOCK=off disables control, and fb_test skips it.
static const char *const gpufreq_keep = "/proc/gpufreq/gpufreq_opp_freq";
static int gpufreq_low;
static int gpufreq_hi;
static int gpufreq_pinned;
static int gpufreq_boosted;
static int gpufreq_relax_fails;
static double gpufreq_idle_deadline_ms;
static double fb_last_show_ms;

static int gpufreq_write(int khz)
{
	int fd = open(gpufreq_keep, O_WRONLY | O_CLOEXEC);
	if (fd < 0)
		return -errno;
	char s[16];
	int n = snprintf(s, sizeof(s), "%d", khz);
	int err = write(fd, s, n) == n ? 0 : -EIO;
	close(fd);
	return err;
}

static void clock_up(void)
{
	if (g.fb_test)
		return;
	const char *want = getenv("TECHO5_GPU_CLOCK");
	if (want && !strcmp(want, "off"))
		return;
	FILE *f = fopen("/proc/gpufreq/gpufreq_opp_dump", "re");
	if (!f)
		return;
	int hi = 0, lo = 0, khz;
	char line[128];
	while (fgets(line, sizeof(line), f)) {
		const char *at = strstr(line, "freq = ");
		if (at && sscanf(at, "freq = %d", &khz) == 1 && khz > 0) {
			hi = khz > hi ? khz : hi;
			lo = !lo || khz < lo ? khz : lo;
		}
	}
	fclose(f);
	if (!hi)
		return;
	gpufreq_hi = hi;
	gpufreq_low = lo;
	if (want && !strcmp(want, "max")) {
		if (!gpufreq_write(hi)) {
			gpufreq_pinned = 1;
			gpufreq_boosted = 1;
			say("GPU clock kept at %d MHz (lowest %d)", hi / 1000, lo / 1000);
		}
		return;
	}
	if (hi > lo)
		say("GPU burst clock ready (%d-%d MHz)", lo / 1000, hi / 1000);
}

// On-demand burst boost for MediaTek MT8163+Panfrost where kernel DVFS stays stuck at lowest OPP
// (299 MHz) because Mesa does not feed Arm's proprietary utilization hook. All OPPs share voltage
// (1150 mV); boosting only during active animation/scroll bursts and dropping after 600 ms idle
// gives +74% GPU fillrate with zero idle thermal cost.
static void clock_burst_touch(double now, int burst)
{
	if (gpufreq_pinned || gpufreq_hi <= gpufreq_low)
		return;
	if (burst) {
		if (!gpufreq_boosted && !gpufreq_write(gpufreq_hi)) {
			gpufreq_boosted = 1;
			gpufreq_relax_fails = 0;
		}
		if (gpufreq_boosted)
			gpufreq_idle_deadline_ms = now + 600.0;
	}
}

static int clock_burst_wait_ms(void)
{
	if (!gpufreq_boosted || gpufreq_pinned)
		return -1;
	double left = gpufreq_idle_deadline_ms - now_ms();
	return left > 0 ? (int)(left + 0.999) : 0;
}

static void clock_burst_maybe_relax(void)
{
	if (!gpufreq_boosted || gpufreq_pinned)
		return;
	if (now_ms() >= gpufreq_idle_deadline_ms) {
		// Write the lowest OPP first, then 0 (release fixed hold), matching clock_down(), so
		// kernels where 0 only releases the hold do not leave Mali parked at max frequency.
		int err = 0;
		if (gpufreq_low)
			err = gpufreq_write(gpufreq_low);
		int err0 = gpufreq_write(0);
		if (!err && !err0) {
			gpufreq_boosted = 0;
			gpufreq_relax_fails = 0;
			gpufreq_idle_deadline_ms = 0;
		} else if (++gpufreq_relax_fails >= 3) {
			// Stop retrying after 3 consecutive failures so poll() never spins.
			gpufreq_boosted = 0;
			gpufreq_idle_deadline_ms = 0;
		} else {
			gpufreq_idle_deadline_ms = now_ms() + 1000.0;
		}
	}
}

static void clock_down(void)
{
	if (gpufreq_boosted || gpufreq_pinned || gpufreq_relax_fails > 0) {
		if (gpufreq_low)
			gpufreq_write(gpufreq_low);
		gpufreq_write(0); // and the kernel's own choice again
	}
	gpufreq_low = 0;
	gpufreq_hi = 0;
	gpufreq_pinned = 0;
	gpufreq_boosted = 0;
	gpufreq_relax_fails = 0;
	gpufreq_idle_deadline_ms = 0;
}

static int fb_start(void)
{
	const char *test = getenv("TECHO5_GPU_FB_TEST");
	if (test)
		return fb_test(test);
	int fd = open("/dev/fb0", O_RDWR | O_CLOEXEC);
	if (fd < 0)
		return -errno;
	struct fb_var_screeninfo v;
	struct fb_fix_screeninfo f;
	if (ioctl(fd, FBIOGET_VSCREENINFO, &v) || ioctl(fd, FBIOGET_FSCREENINFO, &f)) {
		close(fd);
		return -ENODEV;
	}
	int bgra = v.red.offset == 16 && v.green.offset == 8 && v.blue.offset == 0;
	int rgba = v.red.offset == 0 && v.green.offset == 8 && v.blue.offset == 16;
	if (v.bits_per_pixel != 32 || (!bgra && !rgba) || !side_ok(v.xres) || !side_ok(v.yres) ||
	    f.line_length < v.xres * 4) {
		say("a framebuffer of %ux%u at %u bits, red at bit %u: not one this draws on", v.xres, v.yres,
		    v.bits_per_pixel, v.red.offset);
		close(fd);
		return -ENODEV;
	}
	size_t page = (size_t)f.line_length * v.yres;
	uint32_t pages = v.yres_virtual / v.yres;
	if (f.smem_len && (size_t)f.smem_len < page * pages)
		pages = f.smem_len / page;
	if (pages < 3) {
		// With fewer than three pages the next one can be the page on show, or one the panel has not
		// left yet: the cores keep the panel rather than the GPU drawing in view.
		say("the framebuffer has %u pages, three needed", pages);
		close(fd);
		return -ENODEV;
	}
	void *mem = mmap(NULL, page * pages, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	if (mem == MAP_FAILED) {
		close(fd);
		return -ENOMEM;
	}
	g.fb = fd, g.fb_var = v, g.fb_mem = mem, g.fb_size = page * pages;
	g.fb_line = f.line_length, g.fb_pages = pages, g.fb_bgra = bgra;
	g.fb_page = v.yoffset / v.yres < pages ? v.yoffset / v.yres : 0;
	g.pw = v.xres, g.ph = v.yres;
	return 0;
}

// fb_open makes the picture the panel's pixels are drawn into.
static int fb_open(void)
{
	size_t size = (size_t)g.pw * g.ph * 4;
	int fd = memfd_create("techo5-page", MFD_CLOEXEC);
	if (fd < 0)
		return -errno;
	if (ftruncate(fd, size)) {
		close(fd);
		return -ENOMEM;
	}
	void *p = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	if (p == MAP_FAILED) {
		close(fd);
		return -ENOMEM;
	}
	g.page.fd = fd, g.page.p = p, g.page.size = size;
	if (make_offscreen_current())
		return -EIO;
	g.page_tex = texture();
	g.page_img = image_of(fd, g.pw, g.ph, g.fb_bgra);
	if (g.page_img != EGL_NO_IMAGE_KHR) {
		image_texture(GL_TEXTURE_2D, g.page_img);
		if (glGetError() != GL_NO_ERROR) {
			destroy_image(g.dpy, g.page_img);
			g.page_img = EGL_NO_IMAGE_KHR;
		}
	}
	if (g.page_img == EGL_NO_IMAGE_KHR) {
		say("the GPU cannot draw into shared memory here: every frame is read back");
		glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, g.pw, g.ph, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
		if (!g.fb_test)
			g.caps.scanout_kind = g.fb_bgra ? SCANOUT_FBDEV_READBACK_SWAP : SCANOUT_FBDEV_READBACK;
	} else if (!g.fb_test) {
		g.caps.scanout_kind = SCANOUT_FBDEV_IMPORT;
	}
	glGenFramebuffers(1, &g.page_fbo);
	glBindFramebuffer(GL_FRAMEBUFFER, g.page_fbo);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, g.page_tex, 0);
	return glCheckFramebufferStatus(GL_FRAMEBUFFER) == GL_FRAMEBUFFER_COMPLETE ? 0 : -EINVAL;
}

static void copy_rgba_neon(uint8_t *dst, const uint8_t *src, size_t bytes)
{
#if defined(__ARM_NEON)
	size_t i = 0;
	if ((((uintptr_t)dst | (uintptr_t)src) & 15) == 0) {
		uint64_t *d64 = (uint64_t *)__builtin_assume_aligned(dst, 16);
		const uint64_t *s64 = (const uint64_t *)__builtin_assume_aligned(src, 16);
		for (; i + 64 <= bytes; i += 64) {
			__builtin_prefetch(src + i + 256, 0, 0);
			uint64x2_t a = vld1q_u64(s64 + (i >> 3) + 0);
			uint64x2_t b = vld1q_u64(s64 + (i >> 3) + 2);
			uint64x2_t c = vld1q_u64(s64 + (i >> 3) + 4);
			uint64x2_t d = vld1q_u64(s64 + (i >> 3) + 6);
			vst1q_u64(d64 + (i >> 3) + 0, a);
			vst1q_u64(d64 + (i >> 3) + 2, b);
			vst1q_u64(d64 + (i >> 3) + 4, c);
			vst1q_u64(d64 + (i >> 3) + 6, d);
		}
	} else {
		for (; i + 64 <= bytes; i += 64) {
			__builtin_prefetch(src + i + 256, 0, 0);
			uint8x16_t a = vld1q_u8(src + i + 0);
			uint8x16_t b = vld1q_u8(src + i + 16);
			uint8x16_t c = vld1q_u8(src + i + 32);
			uint8x16_t d = vld1q_u8(src + i + 48);
			vst1q_u8(dst + i + 0, a);
			vst1q_u8(dst + i + 16, b);
			vst1q_u8(dst + i + 32, c);
			vst1q_u8(dst + i + 48, d);
		}
	}
	if (i < bytes)
		memcpy(dst + i, src + i, bytes - i);
#else
	memcpy(dst, src, bytes);
#endif
}

static void copy_rgba_to_bgra(uint8_t *dst, const uint8_t *src, size_t bytes)
{
	size_t i = 0;
#if defined(__ARM_NEON)
	for (; i + 64 <= bytes; i += 64) {
		__builtin_prefetch(src + i + 256, 0, 0);
		uint8x16x4_t px = vld4q_u8(src + i);
		uint8x16_t tmp = px.val[0];
		px.val[0] = px.val[2];
		px.val[2] = tmp;
		vst4q_u8(dst + i, px);
	}
#endif
	for (; i + 4 <= bytes; i += 4) {
		dst[i + 0] = src[i + 2];
		dst[i + 1] = src[i + 1];
		dst[i + 2] = src[i + 0];
		dst[i + 3] = src[i + 3];
	}
}

// 1-deep asynchronous fbdev pan worker for 3+ page fbdev rings (e.g. Echo Show 8 MT8163):
// With >= 3 pages, while the worker blocks inside ioctl(FBIOPAN_DISPLAY, P1) waiting for vsync,
// the main thread renders Frame N+1 on Mali and copies into untouched page P2 in parallel,
// waiting for P1 only right before submitting P2. Zero tearing, zero page hazards.
static struct {
	int started;
	int quit;
	int pending;
	int err;
	struct fb_var_screeninfo var;
	pthread_t tid;
	pthread_mutex_t mu;
	pthread_cond_t cv;
} fb_pan = {
	.mu = PTHREAD_MUTEX_INITIALIZER,
	.cv = PTHREAD_COND_INITIALIZER,
};

static void *fb_pan_worker(void *arg)
{
	(void)arg;
	pthread_mutex_lock(&fb_pan.mu);
	for (;;) {
		while (!fb_pan.pending && !fb_pan.quit)
			pthread_cond_wait(&fb_pan.cv, &fb_pan.mu);
		if (fb_pan.quit && !fb_pan.pending)
			break;
		struct fb_var_screeninfo v = fb_pan.var;
		pthread_mutex_unlock(&fb_pan.mu);

		int e = 0;
		if (ioctl(g.fb, FBIOPAN_DISPLAY, &v) != 0)
			e = -errno;

		pthread_mutex_lock(&fb_pan.mu);
		fb_pan.err = e;
		fb_pan.pending = 0;
		pthread_cond_broadcast(&fb_pan.cv);
	}
	pthread_mutex_unlock(&fb_pan.mu);
	return NULL;
}

static void fb_pan_ensure_started(void)
{
	if (fb_pan.started || g.fb < 0 || g.fb_pages < 3 || g.fb_test)
		return;
	const char *env = getenv("TECHO5_GPU_FB_ASYNC");
	if (env && !strcmp(env, "0"))
		return;
	if (pthread_create(&fb_pan.tid, NULL, fb_pan_worker, NULL) == 0)
		fb_pan.started = 1;
}

static int fb_pan_wait(void)
{
	if (!fb_pan.started)
		return 0;
	pthread_mutex_lock(&fb_pan.mu);
	while (fb_pan.pending)
		pthread_cond_wait(&fb_pan.cv, &fb_pan.mu);
	int e = fb_pan.err;
	fb_pan.err = 0;
	pthread_mutex_unlock(&fb_pan.mu);
	if (e < 0)
		set_err(ERR_CLASS_SCANOUT, 0);
	return e;
}

static void fb_pan_stop(void)
{
	if (!fb_pan.started)
		return;
	pthread_mutex_lock(&fb_pan.mu);
	fb_pan.quit = 1;
	pthread_cond_broadcast(&fb_pan.cv);
	pthread_mutex_unlock(&fb_pan.mu);
	pthread_join(fb_pan.tid, NULL);
	fb_pan.started = 0;
	fb_pan.quit = 0;
	fb_pan.pending = 0;
	fb_pan.err = 0;
}

// fb_show puts the drawn picture on the page not on show, and pans to it.
static int fb_show(void)
{
	double t0 = now_ms();
	int burst = (g.fx_every > 0) || (fb_last_show_ms > 0 && (t0 - fb_last_show_ms) < 200.0);
	fb_last_show_ms = t0;
	clock_burst_touch(t0, burst);

	int need_swap = 0;
	if (g.page_img != EGL_NO_IMAGE_KHR) {
		glFinish(); // the picture is whole in its memory once the GPU is done
	} else {
		glReadPixels(0, 0, g.pw, g.ph, GL_RGBA, GL_UNSIGNED_BYTE, g.page.p);
		need_swap = g.fb_bgra;
	}
	if (glGetError() != GL_NO_ERROR) {
		set_err(ERR_CLASS_GL, 0);
		return -EIO;
	}
	double t1 = debug ? now_ms() : 0;
	fb_pan_ensure_started();
	uint32_t next = g.fb_pages > 1 ? (g.fb_page + 1) % g.fb_pages : 0;
	uint8_t *dst = g.fb_mem + (size_t)next * g.ph * g.fb_line;
	const uint8_t *src = g.page.p;
	if (need_swap) {
		if (g.fb_line == g.pw * 4)
			copy_rgba_to_bgra(dst, src, g.page.size);
		else
			for (uint32_t y = 0; y < g.ph; y++)
				copy_rgba_to_bgra(dst + (size_t)y * g.fb_line, src + (size_t)y * g.pw * 4, (size_t)g.pw * 4);
	} else if (g.fb_line == g.pw * 4) {
		copy_rgba_neon(dst, src, g.page.size);
	} else {
		for (uint32_t y = 0; y < g.ph; y++)
			copy_rgba_neon(dst + (size_t)y * g.fb_line, src + (size_t)y * g.pw * 4, (size_t)g.pw * 4);
	}
	double t2 = debug ? now_ms() : 0;
	struct fb_var_screeninfo v = g.fb_var;
	v.xoffset = 0, v.yoffset = next * g.ph;
	int prev_err = 0;
	if (!g.fb_test) {
		if (fb_pan.started) {
			// Drain any previous pan before queuing next; preserve prior scanout error
			// without dropping the newly copied frame or desynchronizing g.fb_page.
			prev_err = fb_pan_wait();
			pthread_mutex_lock(&fb_pan.mu);
			fb_pan.var = v;
			fb_pan.pending = 1;
			pthread_cond_signal(&fb_pan.cv);
			pthread_mutex_unlock(&fb_pan.mu);
		} else if (ioctl(g.fb, FBIOPAN_DISPLAY, &v)) {
			set_err(ERR_CLASS_SCANOUT, 0);
			return -errno;
		}
	}
	g.fb_page = next;
	double t3 = now_ms();
	record_flip_metric(now_ns(), 0, (uint32_t)((t3 - t0) * 1000.0));
	if (debug)
		say("show: the GPU %.2f ms, copy to page %u %.2f ms, pan %.2f ms", t1 - t0, next, t2 - t1, t3 - t2);
	return prev_err;
}

// ---- color ----

// color_props finds the CRTC's CTM and GAMMA_LUT, and puts back to the identity either one that a
// process before this one left set: a tint must not outlive the echod that asked for it.
static void color_props(void)
{
	drmModeObjectProperties *pr = drmModeObjectGetProperties(g.drm, g.crtc, DRM_MODE_OBJECT_CRTC);
	uint64_t ctm = 0, lut = 0;
	for (uint32_t i = 0; pr && i < pr->count_props; i++) {
		drmModePropertyRes *p = drmModeGetProperty(g.drm, pr->props[i]);
		if (!p)
			continue;
		if (!strcmp(p->name, "CTM"))
			g.ctm_prop = p->prop_id, ctm = pr->prop_values[i];
		else if (!strcmp(p->name, "GAMMA_LUT"))
			g.lut_prop = p->prop_id, lut = pr->prop_values[i];
		else if (!strcmp(p->name, "GAMMA_LUT_SIZE"))
			g.lut_size = pr->prop_values[i];
		drmModeFreeProperty(p);
	}
	drmModeFreeObjectProperties(pr);
	// An MT8163 device tree from before its CCORR's fallback was mediatek,mt8183-disp-ccorr has the
	// driver write 1.0 as 0x800, which the block reads as -2.0: no matrix there rather than a wrong one.
	char compat[128] = { 0 };
	int fd = open("/proc/device-tree/soc/ccorr@1400d000/compatible", O_RDONLY | O_CLOEXEC);
	if (fd >= 0) {
		ssize_t n = read(fd, compat, sizeof(compat) - 1);
		close(fd);
		for (ssize_t i = 0; i < n; i++)
			if (!compat[i])
				compat[i] = ' ';
		if (strstr(compat, "mt8163-disp-ccorr") && strstr(compat, "mt8192-disp-ccorr")) {
			say("the CCORR's device tree gives the wrong coefficient scale; no color matrix");
			g.ctm_prop = 0, ctm = 0;
		}
	}
	if (!g.lut_prop || g.lut_size < 2)
		g.lut_prop = 0, g.lut_size = 0;
	g.ctm_set = ctm != 0, g.lut_set = lut != 0;
}

// set_blob sets prop to a blob of data, a commit that waits for the vblank it takes effect at.
static int set_blob(uint32_t prop, const void *data, size_t size)
{
	uint32_t blob;
	if (drmModeCreatePropertyBlob(g.drm, data, size, &blob))
		return -errno;
	int err = drmModeObjectSetProperty(g.drm, g.crtc, DRM_MODE_OBJECT_CRTC, prop, blob) ? -errno : 0;
	drmModeDestroyPropertyBlob(g.drm, blob); // the CRTC's state keeps its own reference
	return err;
}

// set_color puts c (or the identity, for what is not given) into the CRTC's color blocks. Mainline
// mediatek-drm leaves a block as it was when its property is cleared, so the identity is set, not
// nothing: the MT8183's CCORR at the identity passes pixels through exactly (1.0 is 1024 there), and
// its GAMMA stays in relay until a curve is first set.
static int set_color(uint32_t flags, const struct color *c)
{
	int err = 0;
	if (g.ctm_prop && ((flags & 1) || g.ctm_set)) {
		struct drm_color_ctm ctm;
		for (int i = 0; i < 9; i++) {
			int64_t v = (flags & 1) ? c->m[i] : (i % 4 == 0 ? 65536 : 0);
			uint64_t mag = (uint64_t)(v < 0 ? -v : v) << 16; // 16.16 to S31.32, sign and magnitude
			ctm.matrix[i] = v < 0 ? mag | 1ULL << 63 : mag;
		}
		err = set_blob(g.ctm_prop, &ctm, sizeof(ctm));
		g.ctm_set = 1;
	}
	if (!err && g.lut_prop && ((flags & 2) || g.lut_set)) {
		struct drm_color_lut *lut = calloc(g.lut_size, sizeof(*lut));
		if (!lut)
			return -ENOMEM;
		for (uint32_t k = 0; k < g.lut_size; k++) {
			uint32_t x = k * 255 * 256 / (g.lut_size - 1); // the input, 8.8 fixed point
			uint32_t i = x >> 8, f = x & 255, j = i < 255 ? i + 1 : 255;
			uint16_t *ch[3] = { &lut[k].red, &lut[k].green, &lut[k].blue };
			for (int n = 0; n < 3; n++)
				*ch[n] = (flags & 2) ? (uint16_t)((c->curve[n][i] * (256 - f) + c->curve[n][j] * f) >> 8)
						     : (uint16_t)(x * 65535 / (255 * 256));
		}
		err = set_blob(g.lut_prop, lut, g.lut_size * sizeof(*lut));
		free(lut);
		g.lut_set = 1;
	}
	return err;
}

static void update_eff_tone(void)
{
	if (!g.ctm_on && !g.post_on) {
		g.eff_tone_on = 0;
		for (int i = 0; i < 9; i++)
			g.eff_ctm[i] = (i % 4 == 0) ? 1.0f : 0.0f;
		g.eff_off[0] = g.eff_off[1] = g.eff_off[2] = 0.0f;
		return;
	}
	g.eff_tone_on = 1;
	if (g.ctm_on && !g.post_on) {
		memcpy(g.eff_ctm, g.ctm, sizeof(g.eff_ctm));
		g.eff_off[0] = g.eff_off[1] = g.eff_off[2] = 0.0f;
		return;
	}
	if (!g.ctm_on && g.post_on) {
		memcpy(g.eff_ctm, g.post_m, sizeof(g.eff_ctm));
		memcpy(g.eff_off, g.post_off, sizeof(g.eff_off));
		return;
	}
	// Compose eff = ctm * post (both stored column-major: m[col*3 + row]).
	for (int col = 0; col < 3; col++) {
		for (int row = 0; row < 3; row++) {
			float s = 0.0f;
			for (int k = 0; k < 3; k++)
				s += g.ctm[k * 3 + row] * g.post_m[col * 3 + k];
			g.eff_ctm[col * 3 + row] = s;
		}
	}
	for (int row = 0; row < 3; row++) {
		float s = 0.0f;
		for (int k = 0; k < 3; k++)
			s += g.ctm[k * 3 + row] * g.post_off[k];
		g.eff_off[row] = s;
	}
}

static int post_filter(struct req *r, int *fd)
{
	if (!g.open)
		return -ENODEV;
	uint32_t flags = r->a[0] & 1;
	if (!flags) {
		g.post_on = 0;
		update_eff_tone();
		return 0;
	}
	int err = shm_take(&g.post_filter, fd, sizeof(struct post_filter));
	if (err)
		return err;
	const struct post_filter *pf = g.post_filter.p;
	for (int i = 0; i < 9; i++)
		g.post_m[i % 3 * 3 + i / 3] = pf->m[i] / 65536.0f;
	for (int i = 0; i < 3; i++)
		g.post_off[i] = pf->off[i] / 65536.0f;
	g.post_on = 1;
	update_eff_tone();
	return 0;
}

static int color(struct req *r, int *fd, struct rep *out)
{
	if (!g.open)
		return -ENODEV;
	uint32_t flags = r->a[0] & 3;
	int err = 0;
	if (flags && (err = shm_take(&g.color, fd, sizeof(struct color))))
		return err;
	if (g.fb >= 0) {
		// No color blocks behind the framebuffer: the matrix goes into the shaders that draw the
		// panel's pixels, and what is on the panel is drawn again with it, as a block would have
		// changed it without a new frame.
		const struct color *c = g.color.p;
		g.ctm_on = 0;
		for (int i = 0; (flags & 1) && i < 9; i++) {
			g.ctm[i % 3 * 3 + i / 3] = c->m[i] / 65536.0f;
			if (c->m[i] != (i % 4 == 0 ? 65536 : 0))
				g.ctm_on = 1;
		}
		update_eff_tone();
		out->a[0] = 0, out->a[1] = 1;
		if (g.canvas_shown)
			return redraw();
		if (g.fx_shown && !g.fx_nasked && !g.fx_niasked)
			return fx_again_ex(1);
		return 0;
	}
	err = set_color(flags, g.color.p);
	out->a[0] = g.lut_size;
	out->a[1] = (g.ctm_prop ? 1 : 0) | (g.lut_prop ? 2 : 0);
	return err;
}

// ---- the camera ----

static int target(GLuint *tex, GLuint *fbo, uint32_t w, uint32_t h)
{
	if (!*tex) {
		*tex = texture();
		glGenFramebuffers(1, fbo);
	}
	glBindTexture(GL_TEXTURE_2D, *tex);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, w, h, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	glBindFramebuffer(GL_FRAMEBUFFER, *fbo);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, *tex, 0);
	return glCheckFramebufferStatus(GL_FRAMEBUFFER) == GL_FRAMEBUFFER_COMPLETE ? 0 : -EINVAL;
}

// dma_target makes the linear buffer a YUYV picture of w x h is drawn into, w/2 x h RGBA texels
// whose bytes in memory are R, G, B, A (DRM's ABGR8888), and exports it as a dmabuf.
static int dma_target(uint32_t w, uint32_t h, int *fd, uint32_t *stride)
{
	*fd = -1;
	if (g.dma_bo && g.dma_w == w && g.dma_h == h)
		return 0;
	if (g.dma_bo) {
		glDeleteFramebuffers(1, &g.dma_fbo);
		glDeleteTextures(1, &g.dma_tex);
		destroy_image(g.dpy, g.dma_img);
		gbm_bo_destroy(g.dma_bo);
		g.dma_bo = NULL;
	}
	struct gbm_bo *bo = gbm_bo_create(g.gbm, w / 2, h, GBM_FORMAT_ABGR8888, GBM_BO_USE_RENDERING | GBM_BO_USE_LINEAR);
	if (!bo)
		return -ENOMEM;
	int dfd = gbm_bo_get_fd(bo);
	EGLint attrs[] = {
		EGL_WIDTH, (EGLint)(w / 2), EGL_HEIGHT, (EGLint)h,
		EGL_LINUX_DRM_FOURCC_EXT, GBM_FORMAT_ABGR8888,
		EGL_DMA_BUF_PLANE0_FD_EXT, dfd,
		EGL_DMA_BUF_PLANE0_OFFSET_EXT, 0,
		EGL_DMA_BUF_PLANE0_PITCH_EXT, (EGLint)gbm_bo_get_stride(bo),
		EGL_NONE };
	if (!create_image || !image_texture) {
		close(dfd);
		gbm_bo_destroy(bo);
		return -ENOSYS;
	}
	EGLImageKHR img = create_image(g.dpy, EGL_NO_CONTEXT, EGL_LINUX_DMA_BUF_EXT, NULL, attrs);
	if (img == EGL_NO_IMAGE_KHR) {
		close(dfd);
		gbm_bo_destroy(bo);
		return -EINVAL;
	}
	glGenTextures(1, &g.dma_tex);
	glBindTexture(GL_TEXTURE_2D, g.dma_tex);
	image_texture(GL_TEXTURE_2D, img);
	glGenFramebuffers(1, &g.dma_fbo);
	glBindFramebuffer(GL_FRAMEBUFFER, g.dma_fbo);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, g.dma_tex, 0);
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		glBindFramebuffer(GL_FRAMEBUFFER, 0);
		glDeleteFramebuffers(1, &g.dma_fbo);
		glDeleteTextures(1, &g.dma_tex);
		g.dma_fbo = g.dma_tex = 0;
		destroy_image(g.dpy, img);
		gbm_bo_destroy(bo);
		close(dfd);
		return -EINVAL;
	}
	g.dma_bo = bo, g.dma_img = img, g.dma_w = w, g.dma_h = h;
	*fd = dfd;
	*stride = gbm_bo_get_stride(bo);
	return 0;
}

static int develop(struct req *r, int fds[3], struct rep *out, int *out_fd)
{
	if (!(g.caps.flags & CAP_CAMERA_GL)) {
		set_err(ERR_CLASS_SHADER, 0);
		return -ENOSYS;
	}
	uint32_t w = r->a[0], h = r->a[1], bpl = r->a[2], bluefirst = r->a[3], mode = r->a[4];
	int err;
	if (mode > 3 || !side_ok(w) || !side_ok(h) || bpl == 0 || bpl > 2 * MAX_SIDE ||
	    (uint64_t)bpl * 4 < (uint64_t)w * 5 || w % 8 || h % 2)
		return -EINVAL;
	uint64_t need = mode == 0 ? (uint64_t)w * h * 4 : mode == 3 ? (uint64_t)w * h * 3 / 2 : (uint64_t)w * h * 2;
	if ((err = shm_take(&g.raw, &fds[0], (uint64_t)bpl * h)) || (err = shm_take(&g.tables, &fds[1], 3 * 2048)))
		return err;
	// The out buffer is taken whenever it is passed, used or not, so a later read-back finds it mapped.
	if ((fds[2] >= 0 || mode != 2) && (err = shm_take(&g.out, &fds[2], mode == 2 ? 1 : need)))
		return err;
	if (make_offscreen_current())
		return -EIO;
	if (!g.raw_tex) {
		g.raw_tex = texture();
		g.tab_tex = texture();
	}
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.raw_tex);
	if (w != g.dw || h != g.dh || bpl != g.dbpl) {
		glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE, bpl, h, 0, GL_LUMINANCE, GL_UNSIGNED_BYTE, NULL);
		if ((err = target(&g.smp_tex, &g.smp_fbo, w, h)) || (err = target(&g.rgb_tex, &g.rgb_fbo, w, h)) ||
		    (err = target(&g.yuyv_tex, &g.yuyv_fbo, w / 2, h)))
			return err;
		g.dw = w, g.dh = h, g.dbpl = bpl;
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, g.raw_tex);
	}
	double t0 = debug ? now_ms() : 0;
	glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, bpl, h, GL_LUMINANCE, GL_UNSIGNED_BYTE, g.raw.p);
	glActiveTexture(GL_TEXTURE1);
	glBindTexture(GL_TEXTURE_2D, g.tab_tex);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_LUMINANCE, 2048, 3, 0, GL_LUMINANCE, GL_UNSIGNED_BYTE, g.tables.p);

	glDisable(GL_BLEND);
	glBindFramebuffer(GL_FRAMEBUFFER, g.smp_fbo);
	glViewport(0, 0, w, h);
	glUseProgram(g.p_unpack);
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.raw_tex);
	glUniform1i(glGetUniformLocation(g.p_unpack, "raw"), 0);
	glUniform2f(glGetUniformLocation(g.p_unpack, "size"), w, h);
	glUniform1f(glGetUniformLocation(g.p_unpack, "bpl"), bpl);
	quad();

	glBindFramebuffer(GL_FRAMEBUFFER, g.rgb_fbo);
	glUseProgram(g.p_develop);
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, g.smp_tex);
	glUniform1i(glGetUniformLocation(g.p_develop, "samples"), 0);
	glUniform1i(glGetUniformLocation(g.p_develop, "tables"), 1);
	glUniform2f(glGetUniformLocation(g.p_develop, "size"), w, h);
	glUniform1f(glGetUniformLocation(g.p_develop, "bluefirst"), bluefirst);
	quad();
	double t1 = 0, t2 = 0;
	if (debug) {
		t1 = now_ms();
		glFinish();
		t2 = now_ms();
	}
	if (mode == 1 || mode == 2) {
		if (mode == 2) {
			uint32_t stride = 0;
			if ((err = dma_target(w, h, out_fd, &stride)))
				return err;
			if (*out_fd >= 0)
				out->a[0] = 1, out->a[1] = stride;
			glBindFramebuffer(GL_FRAMEBUFFER, g.dma_fbo);
		} else {
			glBindFramebuffer(GL_FRAMEBUFFER, g.yuyv_fbo);
		}
		glViewport(0, 0, w / 2, h);
		glUseProgram(g.p_yuyv);
		glActiveTexture(GL_TEXTURE0);
		glBindTexture(GL_TEXTURE_2D, g.rgb_tex);
		glUniform1i(glGetUniformLocation(g.p_yuyv, "rgb"), 0);
		glUniform2f(glGetUniformLocation(g.p_yuyv, "size"), w, h);
		quad();
		if (mode == 1)
			glReadPixels(0, 0, w / 2, h, GL_RGBA, GL_UNSIGNED_BYTE, g.out.p);
		else
			glFinish(); // the encoder reads it as soon as the reply is out
	} else if (mode == 3) {
		uint8_t *dst = g.out.p;
		for (int pl = 0; pl < 3; pl++) {
			uint32_t pw = pl ? w / 2 : w, ph = pl ? h / 2 : h;
			if (!g.plane_tex[pl] || w != g.plw || h != g.plh) {
				if ((err = target(&g.plane_tex[pl], &g.plane_fbo[pl], pw / 4, ph)))
					return err;
				if (pl == 2)
					g.plw = w, g.plh = h;
			}
			glBindFramebuffer(GL_FRAMEBUFFER, g.plane_fbo[pl]);
			glViewport(0, 0, pw / 4, ph);
			glUseProgram(g.p_planar);
			glActiveTexture(GL_TEXTURE0);
			glBindTexture(GL_TEXTURE_2D, g.rgb_tex);
			glUniform1i(glGetUniformLocation(g.p_planar, "rgb"), 0);
			glUniform2f(glGetUniformLocation(g.p_planar, "size"), w, h);
			glUniform1f(glGetUniformLocation(g.p_planar, "plane"), pl);
			quad();
			glReadPixels(0, 0, pw / 4, ph, GL_RGBA, GL_UNSIGNED_BYTE, dst);
			dst += (size_t)pw * ph;
		}
	} else {
		glReadPixels(0, 0, w, h, GL_RGBA, GL_UNSIGNED_BYTE, g.out.p);
	}
	if (debug)
		say("develop %ux%u mode %u: upload+submit %.1f ms, shader %.1f ms, convert+out %.1f ms",
		    w, h, mode, t1 - t0, t2 - t1, now_ms() - t2);
	glBindFramebuffer(GL_FRAMEBUFFER, 0);
	return glGetError() == GL_NO_ERROR ? 0 : -EIO;
}

// ---- the socket ----

static int receive(int sock, struct req *r, int fds[3])
{
	char cbuf[CMSG_SPACE(3 * sizeof(int))];
	struct iovec iov = { r, sizeof(*r) };
	struct msghdr m = { .msg_iov = &iov, .msg_iovlen = 1, .msg_control = cbuf, .msg_controllen = sizeof(cbuf) };
	fds[0] = fds[1] = fds[2] = -1;
	ssize_t n = recvmsg(sock, &m, MSG_CMSG_CLOEXEC);
	if (n <= 0)
		return n == 0 ? 0 : -1;
	// Up to three descriptors are kept; any more, or any with a message of the wrong size, are closed.
	int kept = 0;
	for (struct cmsghdr *c = CMSG_FIRSTHDR(&m); c; c = CMSG_NXTHDR(&m, c))
		if (c->cmsg_level == SOL_SOCKET && c->cmsg_type == SCM_RIGHTS) {
			int k = (c->cmsg_len - CMSG_LEN(0)) / sizeof(int);
			int got[8];
			memcpy(got, CMSG_DATA(c), (k > 8 ? 8 : k) * sizeof(int));
			for (int i = 0; i < k && i < 8; i++) {
				if (n == sizeof(*r) && kept < 3)
					fds[kept++] = got[i];
				else
					close(got[i]);
			}
		}
	return n == sizeof(*r) ? 1 : -1;
}

// reset_color is `techo5-gpu --reset-color`: the CRTC's color blocks put back to the identity, and
// nothing else (no GL). The kernel keeps a CTM and GAMMA_LUT set on the CRTC after the process that set
// them is gone, so a helper that died with the night's tint on left it on the panel, under the
// framebuffer echod draws on instead, which tints on the cores as well. echod runs this once the
// helper has exited.
static int reset_color(void)
{
	g.drm = open_card();
	if (g.drm < 0) { // the framebuffer's panel has no color blocks to keep anything
		if (getenv("TECHO5_GPU_FB_TEST"))
			return 0;
		if (has_drm_card())
			return 1; // a DRM board whose card is gone: not the framebuffer path's to answer for
		gpufreq_write(0); // a helper killed with the clock held leaves it to the kernel again (no-op if absent)
		return !access("/dev/fb0", F_OK) ? 0 : 1;
	}
	drmModeRes *res = drmModeGetResources(g.drm);
	if (!res)
		return 1;
	for (int c = 0; c < res->count_connectors && !g.crtc; c++) {
		drmModeConnector *conn = drmModeGetConnector(g.drm, res->connectors[c]);
		if (conn && conn->connection == DRM_MODE_CONNECTED && conn->count_modes)
			g.crtc = pick_crtc(g.drm, res, conn);
		drmModeFreeConnector(conn);
	}
	drmModeFreeResources(res);
	if (!g.crtc)
		return 1;
	color_props();
	if (!g.ctm_set && !g.lut_set)
		return 0;
	int err = set_color(0, NULL);
	if (err)
		say("could not put the panel's color back: %s", strerror(-err));
	return err ? 1 : 0;
}

// op_stops_fx reports whether request r must stop an active self-timed FX animation. Only
// non-mutating requests (or texture uploads/allocs to slots not referenced by the live FX frame)
// allow self-timing to keep running smoothly without frame corruption.
static int op_stops_fx(const struct req *r)
{
	switch (r->op) {
	case OP_HELLO:
	case OP_CAPS:
	case OP_METRICS:
	case OP_SYNC:
	case OP_COLOR:
	case OP_DEVELOP:
	case OP_FX_ABORT:
		return 0;
	case OP_LIFT:
		// Non-redraw OP_LIFT precedes a present + backlight write: stop self-timing so a mid-gap
		// tick cannot redraw the old frame with the new gain against the old backlight.
		return (r->a[1] & 1) ? 0 : 1;
	case OP_FX_TEXTURE:
	case OP_FX_ALLOC: {
		uint32_t slot = r->a[0];
		if (slot >= FX_TEXTURES)
			return 0;
		if ((g.fx_reads >> slot) & 1)
			return 1;
		for (int i = 0; i < g.fx_npasses; i++)
			if (g.fx_passes[i].to == slot || ((g.fx_passes[i].reads >> slot) & 1))
				return 1;
		for (int i = 0; i < g.fx_nitems; i++)
			if ((g.fx_items[i].reads >> slot) & 1)
				return 1;
		return 0;
	}
	default:
		return 1;
	}
}

int main(int argc, char **argv)
{
	if (argc > 1 && !strcmp(argv[1], "--reset-color"))
		return reset_color();
	if (argc > 1 && !strcmp(argv[1], "--mm21"))
		return mm21_cli(argc, argv, 0);
	if (argc > 1 && !strcmp(argv[1], "--nv12"))
		return mm21_cli(argc, argv, 1);
	int sock = 3;
	debug = getenv("TECHO5_GPU_DEBUG") != NULL;
	setenv("PAN_KBASE_EXIT_ON_LOSS", "1", 0);
	int err = gl_start(), deferred = 0;
	struct req r;
	int fds[3];
	for (;;) {
		clock_burst_maybe_relax();
		int wait = fx_wait();
		int bwait = clock_burst_wait_ms();
		if (bwait >= 0 && (wait < 0 || bwait < wait))
			wait = bwait;
		int poll_drm = (g.drm >= 0 && g.flip_pending && !g.drm_dead);
		if (wait >= 0 || poll_drm) {
			struct pollfd pf[2];
			nfds_t nfds = 1;
			pf[0] = (struct pollfd){ .fd = sock, .events = POLLIN };
			if (poll_drm) {
				pf[1] = (struct pollfd){ .fd = g.drm, .events = POLLIN };
				nfds = 2;
				// Only bound poll by flip_deadline_ms BEFORE timeout is latched; once timed out,
				// keep polling sock + late g.drm events without busy-spinning on wait=0!
				if (!g.flip_timed_out) {
					double left = g.flip_deadline_ms - now_ms();
					int dwait = left > 0 ? (int)(left + 0.999) : 0;
					if (wait < 0 || dwait < wait)
						wait = dwait;
				}
			}
			int ready = poll(pf, nfds, wait);
			if (ready < 0) {
				if (errno == EINTR)
					continue;
				break;
			}
			if (pf[0].revents & (POLLERR | POLLHUP | POLLNVAL))
				break;
			if (poll_drm && (pf[1].revents & (POLLERR | POLLHUP | POLLNVAL))) {
				if (!deferred) {
					deferred = -EIO;
					g.def_class = ERR_CLASS_SCANOUT;
					g.def_op = g.flip_op ? g.flip_op : OP_PRESENT;
					g.def_slot = 0;
					g.def_serial = g.flip_serial;
				}
				g.drm_dead = 1;
				g.flip_timed_out = 1;
				g.fx_every = 0;
			} else if (poll_drm && (pf[1].revents & POLLIN)) {
				drmEventContext ev = { .version = 2, .page_flip_handler = flip_done };
				if (drmHandleEvent(g.drm, &ev) != 0) {
					int e = errno ? -errno : -EIO;
					if (e != -EINTR && e != -EAGAIN) {
						if (!deferred) {
							deferred = e;
							g.def_class = ERR_CLASS_SCANOUT;
							g.def_op = g.flip_op ? g.flip_op : OP_PRESENT;
							g.def_slot = 0;
							g.def_serial = g.flip_serial;
						}
						g.drm_dead = 1;
						g.flip_timed_out = 1;
						g.fx_every = 0;
					}
				}
			}
			if (poll_drm && g.flip_pending && !g.drm_dead && !g.flip_timed_out && now_ms() >= g.flip_deadline_ms) {
				g.flip_timed_out = 1;
				g.metrics.drm_timeouts++;
				if (!deferred) {
					deferred = -ETIMEDOUT;
					g.def_class = ERR_CLASS_SCANOUT;
					g.def_op = g.flip_op ? g.flip_op : OP_PRESENT;
					g.def_slot = 0;
					g.def_serial = g.flip_serial;
				}
				g.fx_every = 0;
			}
			// Always give queued client socket requests priority over self-timed redraws.
			if (!(pf[0].revents & POLLIN)) {
				clock_burst_maybe_relax();
				if (g.fx_every && !g.flip_pending && fx_wait() == 0) {
					if (err || deferred) {
						g.fx_every = 0;
					} else {
						g.err_class = ERR_CLASS_NONE;
						g.err_op = 0;
						g.err_slot = 0;
						g.err_serial = 0;
						g.cur_op = g.fx_op ? g.fx_op : OP_FX_PRESENT;
						g.cur_serial = g.fx_serial;
						int e = fx_again_ex(0);
						if (e) {
							deferred = e;
							g.def_class = g.err_class ? g.err_class : ERR_CLASS_GL;
							g.def_op = g.err_op ? g.err_op : g.cur_op;
							g.def_slot = g.err_slot;
							g.def_serial = g.err_serial ? g.err_serial : g.fx_serial;
							g.fx_every = 0;
						} else {
							g.metrics.self_redraws++;
						}
					}
				}
				continue;
			}
		}
		int got = receive(sock, &r, fds);
		if (got <= 0)
			break;
		if (op_stops_fx(&r))
			g.fx_every = 0;
		struct rep out = { 0 };
		int out_fd = -1;
		g.err_class = ERR_CLASS_NONE;
		g.err_op = r.op;
		g.err_slot = 0;
		g.err_serial = 0;
		g.cur_op = r.op;
		g.cur_serial = (r.op == OP_FX_FRAME) ? r.a[0] : 0;
		int screen_op = (r.op == OP_SYNC || r.op == OP_PRESENT || r.op == OP_PRESENT_FRAME ||
				 r.op == OP_PRESENT_MM21 || r.op == OP_PRESENT_NV12 || r.op == OP_PRESENT_VIDEO_SLOT ||
				 r.op == OP_FX_PRESENT || r.op == OP_FX_FRAME);
		if (err) {
			out.status = err;
			fill_err_reply(&out, ERR_CLASS_DEVICE, r.op, 0, 0);
		} else if (deferred && screen_op) {
			out.status = deferred;
			fill_err_reply(&out, g.def_class, g.def_op, g.def_slot, g.def_serial);
			deferred = 0;
			g.def_class = ERR_CLASS_NONE;
		} else {
			switch (r.op) {
			case OP_HELLO:
				snprintf(out.text, sizeof(out.text), "%s", g.gpu);
				break;
			case OP_CAPS:
				out.a[0] = (uint32_t)sizeof(g.caps);
				memcpy(out.text, &g.caps, sizeof(g.caps));
				break;
			case OP_METRICS: {
				struct gpu_metrics m;
				compute_metrics_percentiles(&m);
				out.a[0] = (uint32_t)sizeof(m);
				memcpy(out.text, &m, sizeof(m));
				break;
			}
			case OP_DISPLAY_OPEN:
				out.status = display_open(&r, &fds[0], &out);
				break;
			case OP_PRESENT:
				out.status = present(&r, &out);
				break;
			case OP_PRESENT_FRAME:
				out.status = present_frame(&r, &fds[0]);
				break;
			case OP_PRESENT_MM21:
				out.status = present_mm21(&r, &fds[0], 0);
				break;
			case OP_PRESENT_NV12:
				out.status = present_mm21(&r, &fds[0], 1);
				break;
			case OP_VIDEO_SLOT:
				out.status = video_slot_set(&r, &fds[0]);
				break;
			case OP_PRESENT_VIDEO_SLOT:
				out.status = present_video_slot(&r);
				break;
			case OP_NV12_CHECK:
				out.status = mm21_check(&r, fds, 1);
				break;
			case OP_MM21_CHECK:
				out.status = mm21_check(&r, fds, 0);
				break;
			case OP_DEVELOP:
				out.status = develop(&r, fds, &out, &out_fd);
				break;
			case OP_BLANK: {
				int pe = fb_pan_wait();
				int be = blank(r.a[0]);
				out.status = be ? be : pe;
				break;
			}
			case OP_COLOR:
				out.status = color(&r, &fds[0], &out);
				break;
			case OP_POST_FILTER:
				out.status = post_filter(&r, &fds[0]);
				break;
			case OP_LIFT:
				out.status = lift(&r);
				break;
			case OP_SYNC:
				if (g.drm >= 0 && g.flip_pending)
					out.status = drm_wait_flip(200);
				else if (g.fb >= 0)
					out.status = fb_pan_wait();
				break;
			case OP_FX_PROGRAM:
				out.status = fx_set_program(&r, &fds[0], &out);
				break;
			case OP_FX_TEXTURE:
				out.status = fx_set_texture(&r, &fds[0]);
				break;
			case OP_FX_ALLOC:
				out.status = fx_alloc_texture(&r);
				break;
			case OP_FX_ABORT:
				g.fx_nasked = 0;
				g.fx_niasked = 0;
				break;
			case OP_FX_PRESENT:
				out.status = fx_present(&r, &fds[0]);
				break;
			case OP_FX_FRAME:
				out.status = fx_frame_submit(&r, &fds[0], &out);
				break;
			case OP_FX_PASS:
				out.status = fx_pass_draw(&r, &fds[0]);
				break;
			case OP_FX_ITEMS:
				out.status = fx_items_take(&r, fds);
				break;
			default:
				out.status = -ENOSYS;
				set_err(ERR_CLASS_PROTO, 0);
			}
			if (out.status < 0 && g.err_class != ERR_CLASS_NONE)
				fill_err_reply(&out, g.err_class, g.err_op, g.err_slot, g.err_serial);
		}
		for (int i = 0; i < 3; i++)
			if (fds[i] >= 0)
				close(fds[i]);
		char cbuf[CMSG_SPACE(sizeof(int))];
		struct iovec iov = { &out, sizeof(out) };
		struct msghdr m = { .msg_iov = &iov, .msg_iovlen = 1 };
		if (out_fd >= 0) {
			m.msg_control = cbuf, m.msg_controllen = sizeof(cbuf);
			struct cmsghdr *c = CMSG_FIRSTHDR(&m);
			c->cmsg_level = SOL_SOCKET, c->cmsg_type = SCM_RIGHTS, c->cmsg_len = CMSG_LEN(sizeof(int));
			memcpy(CMSG_DATA(c), &out_fd, sizeof(int));
		}
		ssize_t sent = sendmsg(sock, &m, 0);
		if (out_fd >= 0)
			close(out_fd);
		if (sent != sizeof(out))
			break;
		if (later) {
			g.err_class = ERR_CLASS_NONE;
			g.err_op = 0;
			g.err_slot = 0;
			g.err_serial = 0;
			g.cur_op = g.later_op ? g.later_op : (g.fx_shown ? (g.fx_op ? g.fx_op : OP_FX_PRESENT) : OP_PRESENT);
			g.cur_serial = g.later_serial;
			int e = later();
			if (e && !deferred) {
				deferred = e;
				g.def_class = g.err_class ? g.err_class : ERR_CLASS_SCANOUT;
				g.def_op = g.err_op ? g.err_op : g.cur_op;
				g.def_slot = g.err_slot;
				g.def_serial = g.err_serial ? g.err_serial : g.cur_serial;
			}
			later = NULL;
			g.later_op = 0;
			g.later_serial = 0;
		}
	}
	if (g.drm >= 0 && g.flip_pending && !g.drm_dead && !g.flip_timed_out)
		drm_wait_flip(200);
	fb_pan_stop();
	for (uint32_t i = 0; i < VIDEO_SLOTS; i++)
		video_slot_clear(&g.vslots[i]);
	free(g.fx_vscratch);
	clock_down();
	return 0;
}
