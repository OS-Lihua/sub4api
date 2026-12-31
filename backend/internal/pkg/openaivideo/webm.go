package openaivideo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/bits"
)

// Only the EBML elements needed to identify WebM and associate a block with
// a video track are inspected. Frame decoding is handled by video_view.
const (
	ebmlHeader  = 0x1a45dfa3
	ebmlDocType = 0x4282
	webmSegment = 0x18538067
	webmTracks  = 0x1654ae6b
	webmCluster = 0x1f43b675

	webmEntry       = 0xae
	webmTrackNumber = 0xd7
	webmTrackType   = 0x83
	webmCodecID     = 0x86
	webmVideo       = 0xe0
	webmPixelWidth  = 0xb0
	webmPixelHeight = 0xba
	webmSimpleBlock = 0xa3
	webmBlockGroup  = 0xa0
	webmBlock       = 0xa1
)

// ebmlData walks a single, bounded container without allocating from declared
// element sizes or recursing through arbitrary input.
type ebmlData []byte

// ebmlVINT decodes the value without its width marker. A width of zero
// indicates an invalid or truncated integer.
func ebmlVINT(b []byte) (uint64, int) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0
	}
	n := bits.LeadingZeros8(b[0]) + 1
	if n > len(b) {
		return 0, 0
	}
	v := uint64(b[0] & (0xff >> n))
	for _, octet := range b[1:n] {
		v = v<<8 | uint64(octet)
	}
	return v, n
}

type ebmlElement struct {
	id      uint32
	body    ebmlData
	unknown bool
}

// unknownID allows a size of all ones only for a streaming Segment or
// Cluster at the appropriate depth. All other elements need a finite size.
func (r *ebmlData) next(unknownID uint32) (ebmlElement, error) {
	rawID, n := ebmlVINT(*r)
	if n == 0 || n > 4 || rawID == 1<<(7*n)-1 {
		return ebmlElement{}, errors.New("invalid EBML element ID")
	}
	id := uint32(rawID) | 1<<(7*n)
	size, m := ebmlVINT((*r)[n:])
	if m == 0 {
		return ebmlElement{}, errors.New("invalid EBML element size")
	}
	data := (*r)[n+m:]
	unknown := size == 1<<(7*m)-1
	if unknown {
		if id != unknownID {
			return ebmlElement{}, errors.New("unexpected unknown EBML element size")
		}
		size = uint64(len(data))
	}
	if size > uint64(len(data)) {
		return ebmlElement{}, errors.New("truncated EBML element")
	}
	*r = data[size:]
	return ebmlElement{id: id, body: data[:size], unknown: unknown}, nil
}

func (r ebmlData) uintValue() uint64 {
	if len(r) > 8 {
		return 0
	}
	var v uint64
	for _, b := range r {
		v = v<<8 | uint64(b)
	}
	return v
}

// ValidateWebM checks the DocType, track metadata and actual video blocks.
// A WebM file can be audio-only even when its MIME type says video/webm.
func ValidateWebM(data []byte) error {
	root := ebmlData(data)
	header, err := root.next(0)
	if err != nil || header.id != ebmlHeader {
		return errors.New("missing or invalid EBML header")
	}
	webm := false
	for len(header.body) > 0 {
		field, err := header.body.next(0)
		if err != nil {
			return err
		}
		if field.id == ebmlDocType {
			if webm || !bytes.Equal(bytes.TrimRight(field.body, "\x00"), []byte("webm")) {
				return errors.New("invalid WebM DocType")
			}
			webm = true
		}
	}
	if !webm {
		return errors.New("missing WebM DocType")
	}
	var segment ebmlData
	for len(root) > 0 {
		el, err := root.next(webmSegment)
		if err != nil {
			return err
		}
		if el.id == 0xec { // Void padding
			continue
		}
		if el.id != webmSegment || segment != nil {
			return errors.New("expected one WebM Segment")
		}
		segment = el.body
	}
	if len(segment) == 0 {
		return errors.New("missing WebM Segment")
	}
	return validateWebMSegment(segment)
}

func validateWebMSegment(segment ebmlData) error {
	// Match media blocks to track numbers. Multiple audio tracks can
	// precede the first video block, especially in browser recordings.
	tracks := make(map[uint64]bool)
	hasFrame := false
	for len(segment) > 0 {
		el, err := segment.next(webmCluster)
		if err != nil {
			return err
		}
		switch el.id {
		case webmTracks:
			if err := readWebMTracks(el.body, tracks); err != nil {
				return err
			}
		case webmCluster:
			found, err := clusterHasWebMVideo(&el, tracks)
			if err != nil {
				return err
			}
			hasFrame = hasFrame || found
			if el.unknown {
				segment = el.body
			}
		}
	}
	if !hasFrame {
		return errors.New("missing WebM video track or frame")
	}
	return nil
}

func readWebMTracks(entries ebmlData, tracks map[uint64]bool) error {
	const maxTracks = 256 // bound the map independently of the file size
	for len(entries) > 0 {
		entry, err := entries.next(0)
		if err != nil {
			return err
		}
		if entry.id != webmEntry {
			continue
		}
		number, video, err := webmTrack(entry.body)
		if err != nil {
			return err
		}
		if _, exists := tracks[number]; exists || len(tracks) >= maxTracks {
			return errors.New("duplicate or excessive WebM tracks")
		}
		tracks[number] = video
	}
	return nil
}

// In live recordings the next Segment child terminates an unknown-size
// Cluster. Peek only at element boundaries, never inside a block payload.
func startsWebMSegmentChild(b ebmlData) bool {
	if len(b) < 4 {
		return false
	}
	switch binary.BigEndian.Uint32(b) {
	case webmCluster, webmTracks, 0x114d9b74, 0x1549a966, // SeekHead, Info
		0x1c53bb6b, 0x1941a469, 0x1043a770, 0x1254c367: // Cues, Attachments, Chapters, Tags
		return true
	}
	return false
}

func clusterHasWebMVideo(cluster *ebmlElement, tracks map[uint64]bool) (bool, error) {
	found := false
	for len(cluster.body) > 0 {
		if cluster.unknown && startsWebMSegmentChild(cluster.body) {
			break
		}
		child, err := cluster.body.next(0)
		if err != nil {
			return false, err
		}
		var block ebmlData
		switch child.id {
		case webmSimpleBlock:
			block = child.body
		case webmBlockGroup:
			for len(child.body) > 0 {
				field, err := child.body.next(0)
				if err != nil {
					return false, err
				}
				if field.id == webmBlock {
					if block != nil {
						return false, errors.New("duplicate WebM block")
					}
					block = field.body
				}
			}
		default:
			continue
		}
		number, n := ebmlVINT(block)
		// Track number, signed timecode, flags, nonempty payload.
		if n == 0 || number == 0 || len(block) <= n+3 {
			return false, errors.New("invalid WebM block")
		}
		found = found || tracks[number]
	}
	return found, nil
}

func webmTrack(entry ebmlData) (uint64, bool, error) {
	var number, kind, width, height uint64
	var codec ebmlData
	for len(entry) > 0 {
		field, err := entry.next(0)
		if err != nil {
			return 0, false, err
		}
		switch field.id {
		case webmTrackNumber:
			number = field.body.uintValue()
		case webmTrackType:
			kind = field.body.uintValue()
		case webmCodecID:
			codec = bytes.TrimRight(field.body, "\x00")
		case webmVideo:
			for len(field.body) > 0 {
				dim, err := field.body.next(0)
				if err != nil {
					return 0, false, err
				}
				switch dim.id {
				case webmPixelWidth:
					width = dim.body.uintValue()
				case webmPixelHeight:
					height = dim.body.uintValue()
				}
			}
		}
	}
	if number == 0 || kind == 0 {
		return 0, false, errors.New("invalid WebM track")
	}
	if kind != 1 {
		return number, false, nil
	}
	if width == 0 || height == 0 {
		return 0, false, errors.New("invalid WebM video dimensions")
	}
	switch string(codec) {
	case "V_VP8", "V_VP9", "V_AV1":
		return number, true, nil
	default:
		return 0, false, errors.New("unsupported WebM video codec")
	}
}
