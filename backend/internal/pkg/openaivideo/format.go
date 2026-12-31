package openaivideo

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

// The EBML signature selects the parser. Matroska shares the signature,
// so it is not sufficient to accept a file as WebM.
func hasEBMLHeader(data []byte) bool {
	return len(data) >= 4 && binary.BigEndian.Uint32(data) == ebmlHeader
}

func validateVideo(data []byte) error {
	if hasEBMLHeader(data) {
		return ValidateWebM(data)
	}
	return ValidateMP4(data)
}

// VideoContentType returns the media type of a validated, staged video.
// Browser uploads sometimes use application/octet-stream or a generic name.
func VideoContentType(data []byte) string {
	if hasEBMLHeader(data) {
		return "video/webm"
	}
	return "video/mp4"
}

// VideoFilename keeps a sanitized basename and derives its extension from
// the staged bytes. Direct OAuth uploads pass an empty name for privacy.
func VideoFilename(name string, data []byte) string {
	ext := ".mp4"
	if hasEBMLHeader(data) {
		ext = ".webm"
	}
	name = sanitizeFilename(name)
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		if strings.EqualFold(name[i:], ext) {
			return name
		}
		name = name[:i]
	}
	if name == "" || name == "." || name == ".." {
		name = "video"
	}
	for len(name)+len(ext) > maxFilenameBytes {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	return name + ext
}
