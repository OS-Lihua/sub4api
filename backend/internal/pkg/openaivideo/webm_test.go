package openaivideo

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/stretchr/testify/require"
)

// Small, deterministic EBML fixtures keep validation tests independent of
// local encoders. The FFmpeg test below exercises real encoded streams.
func webmTestElement(id uint32, parts ...[]byte) []byte {
	tag := bytes.TrimLeft(binary.BigEndian.AppendUint32(nil, id), "\x00")
	b := bytes.Join(parts, nil)
	if len(b) < 127 {
		tag = append(tag, 0x80|byte(len(b)))
	} else {
		tag = binary.BigEndian.AppendUint16(tag, 0x4000|uint16(len(b)))
	}
	return append(tag, b...)
}

func webmTestHeader() []byte {
	return webmTestElement(ebmlHeader, webmTestElement(ebmlDocType, []byte("webm")))
}

func webmTestTrack(number, kind byte, codec string) []byte {
	return webmTestElement(webmEntry,
		webmTestElement(webmTrackNumber, []byte{number}),
		webmTestElement(webmTrackType, []byte{kind}),
		webmTestElement(webmCodecID, []byte(codec)),
		webmTestElement(webmVideo, webmTestElement(webmPixelWidth, []byte{64}), webmTestElement(webmPixelHeight, []byte{48})))
}

func webmTestFile(codec string) []byte {
	return append(webmTestHeader(), webmTestElement(webmSegment,
		webmTestElement(webmTracks, webmTestTrack(1, 2, "A_OPUS"), webmTestTrack(2, 1, codec)),
		webmTestElement(webmCluster,
			webmTestElement(webmSimpleBlock, []byte{0x81, 0, 0, 0x80, 1}),
			webmTestElement(webmSimpleBlock, []byte{0x82, 0, 0, 0x80, 2})))...)
}

func TestWebMStreamingAndBlockGroups(t *testing.T) {
	for _, codec := range []string{"V_VP8", "V_VP9", "V_AV1"} {
		require.NoError(t, ValidateWebM(webmTestFile(codec)))
	}
	// An eight-byte unknown Segment size, followed by two unknown-size
	// Clusters. The sole video frame is in a BlockGroup in the second.
	stream := bytes.Join([][]byte{
		webmTestHeader(), webmTestElement(0xec), // Void padding
		{0x18, 0x53, 0x80, 0x67, 1, 255, 255, 255, 255, 255, 255, 255},
		webmTestElement(webmTracks, webmTestElement(0xec), webmTestTrack(1, 2, "A_OPUS"), webmTestTrack(128, 1, "V_VP9")),
		{0x1f, 0x43, 0xb6, 0x75, 0xff},
		webmTestElement(webmSimpleBlock, []byte{0x81, 0, 0, 0x80, 0x1f, 0x43, 0xb6, 0x75}),
		{0x1f, 0x43, 0xb6, 0x75, 0xff},
		webmTestElement(webmBlockGroup, webmTestElement(webmBlock, []byte{0x40, 0x80, 0, 0, 0x80, 1})),
	}, nil)
	require.NoError(t, ValidateWebM(stream))
	require.Error(t, ValidateWebM(stream[:len(stream)-1]))
	require.Error(t, ValidateWebM(append(stream, 0xa3))) // truncated next block
}

func TestWebMRejectsInvalidUploads(t *testing.T) {
	e := webmTestElement
	header := webmTestHeader()
	video := webmTestTrack(1, 1, "V_VP8")
	audio := webmTestTrack(2, 2, "A_OPUS")
	tracks := e(webmTracks, video, audio)
	frame := e(webmCluster, e(webmSimpleBlock, []byte{0x81, 0, 0, 0x80, 1}))
	segment := e(webmSegment, tracks, frame)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	withTrack := func(entry []byte) []byte { return join(header, e(webmSegment, e(webmTracks, entry), frame)) }
	withGroup := func(fields ...[]byte) []byte {
		return join(header, e(webmSegment, tracks, e(webmCluster, e(webmBlockGroup, fields...))))
	}
	block := e(webmBlock, []byte{0x81, 0, 0, 0x80, 1})
	valid := join(header, segment)
	for i := range len(valid) {
		require.Error(t, ValidateWebM(valid[:i]), "truncated at %d", i)
	}
	store := NewStore()
	defer store.Stop()
	for name, data := range map[string][]byte{
		"extension only":     []byte("fake.webm"),
		"Matroska":           join(e(ebmlHeader, e(ebmlDocType, []byte("matroska"))), segment),
		"marker in padding":  join(e(ebmlHeader, e(0xec, e(ebmlDocType, []byte("webm")))), segment),
		"audio only":         join(header, e(webmSegment, e(webmTracks, audio), e(webmCluster, e(webmSimpleBlock, []byte{0x82, 0, 0, 0x80, 1})))),
		"no video frames":    join(header, e(webmSegment, tracks, e(webmCluster, e(webmSimpleBlock, []byte{0x82, 0, 0, 0x80, 1})))),
		"unknown codec":      webmTestFile("V_FAKE"),
		"repeated track":     join(header, e(webmSegment, e(webmTracks, video, video), frame)),
		"zero track number":  withTrack(webmTestTrack(0, 1, "V_VP8")),
		"oversized integer":  withTrack(e(webmEntry, e(webmTrackNumber, bytes.Repeat([]byte{1}, 9)), e(webmTrackType, []byte{1}))),
		"no dimensions":      withTrack(e(webmEntry, e(webmTrackNumber, []byte{1}), e(webmTrackType, []byte{1}), e(webmCodecID, []byte("V_VP8")))),
		"truncated header":   join(e(ebmlHeader, []byte{0x42}), segment),
		"truncated segment":  join(header, e(webmSegment, tracks, frame, []byte{0x1f})),
		"truncated track":    withTrack(e(webmEntry, []byte{webmTrackNumber})),
		"truncated video":    withTrack(e(webmEntry, e(webmVideo, []byte{webmPixelWidth}))),
		"truncated group":    withGroup(block, []byte{webmBlock}),
		"duplicate block":    withGroup(block, block),
		"empty block":        join(header, e(webmSegment, tracks, e(webmCluster, e(webmSimpleBlock, []byte{0x81, 0, 0, 0x80})))),
		"second segment":     join(valid, segment),
		"unknown size track": join(header, e(webmSegment, e(webmTracks, []byte{0xae, 0xff}), frame)),
		"truncated VINT":     join(header, []byte{0x18, 0x53, 0x80, 0x67, 1, 0xff}),
		"huge size":          join(header, []byte{0x18, 0x53, 0x80, 0x67, 1, 255, 255, 255, 255, 255, 255, 254}),
		"invalid ID":         join(header, []byte{0, 0}, segment),
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, ValidateWebM(data))
			parts := videoParts(data)
			parts[1].filename = "demo.webm"
			rec := doUpload(t, store, alice, parts...)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "invalid_file_format", ojson.GetBytes(rec.Body.Bytes(), "error.code").String())
			require.Zero(t, store.used)
		})
	}
}

func TestWebMStagingAndMetadata(t *testing.T) {
	store := NewStore()
	defer store.Stop()
	data := webmTestFile("V_VP9")
	for input, want := range map[string]string{
		"../../movie.webm": "movie.webm", "clip.WEBM": "clip.WEBM", "camera.mp4": "camera.webm",
		"blob": "blob.webm", "": "video.webm", ".mp4": "video.webm",
	} {
		parts := videoParts(data)
		parts[1].filename = input
		rec := doUpload(t, store, alice, parts...)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		response := ojson.ParseBytes(rec.Body.Bytes())
		require.Equal(t, want, response.Get("filename").String())
		id := response.Get("id").String()
		_, ok := lookup(store, bob, id)
		require.False(t, ok)
		owner, valid := alice.owner()
		got, name, release, ok := store.AcquireWithFilename(owner, valid, id)
		require.True(t, ok)
		require.Equal(t, want, name)
		require.Equal(t, data, got)
		require.Equal(t, http.StatusOK, doDelete(store, alice, id).Code)
		release()
		require.Zero(t, store.used)
	}
	require.Equal(t, "video.webm", FileName(WithFile(t.Context(), "file-test", data)))
	require.Equal(t, "camera.mp4", VideoFilename("camera.webm", mp4Fixtures(t)["faststart"]))
	name := VideoFilename(strings.Repeat("视", 300)+".webm", data)
	require.True(t, utf8.ValidString(name))
	require.LessOrEqual(t, len(name), maxFilenameBytes)
	require.True(t, strings.HasSuffix(name, ".webm"))
}

func TestWebMSignedUploadContentType(t *testing.T) {
	target, err := validateUploadURL(signedUploadURL)
	require.NoError(t, err)
	data := webmTestFile("V_VP9")
	tr := &fakeTransport{handle: func(req recordedRequest, _ int) *http.Response {
		require.Equal(t, "application/octet-stream", req.Header.Get("Content-Type"))
		require.Equal(t, data, []byte(req.Body))
		return response(http.StatusCreated, "", "")
	}}
	headers := map[string]string{"content-type": "application/octet-stream"}
	require.NoError(t, putBlob(t.Context(), tr.Do, target, headers, data))
}

func TestWebMFFmpeg(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	encoders, err := exec.Command(bin, "-hide_banner", "-encoders").Output()
	require.NoError(t, err)
	if !bytes.Contains(encoders, []byte("libvpx-vp9")) || !bytes.Contains(encoders, []byte("libopus")) {
		t.Skip("WebM encoders not available")
	}
	for _, audioOnly := range []bool{false, true} {
		args := []string{"-v", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=0.25"}
		if !audioOnly {
			args = append(args, "-f", "lavfi", "-i", "color=s=64x48:d=0.25:r=4", "-c:v", "libvpx-vp9")
		}
		data, err := exec.Command(bin, append(args, "-c:a", "libopus", "-f", "webm", "pipe:1")...).Output()
		require.NoError(t, err)
		if audioOnly {
			require.Error(t, validateVideo(data))
		} else {
			require.NoError(t, validateVideo(data))
		}
	}
}

func FuzzValidateWebM(f *testing.F) {
	f.Add(webmTestFile("V_VP9"))
	f.Add(webmTestHeader())
	f.Add([]byte{0x1a, 0x45, 0xdf, 0xa3, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		if ValidateWebM(data) == nil {
			require.Equal(t, "video/webm", VideoContentType(data))
		}
	})
}
