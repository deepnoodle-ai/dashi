package content

import (
	"bytes"
	"mime"
	"net/http"
	"path"
	"strings"
)

// UnknownMIMEType is what DetectMIMEType returns when neither the name nor the
// bytes identify the content.
const UnknownMIMEType = "application/octet-stream"

// extensionTypes is fixed rather than read from the system's MIME database,
// so detection gives the same answer on every machine and a recorded request
// can be prepared again identically.
var extensionTypes = map[string]string{
	".pdf":  "application/pdf",
	".txt":  "text/plain",
	".md":   "text/markdown",
	".csv":  "text/csv",
	".html": "text/html",
	".htm":  "text/html",
	".json": "application/json",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".dotx": "application/vnd.openxmlformats-officedocument.wordprocessingml.template",
	".doc":  "application/msword",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".ppt":  "application/vnd.ms-powerpoint",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".xls":  "application/vnd.ms-excel",
	".odt":  "application/vnd.oasis.opendocument.text",
	".odp":  "application/vnd.oasis.opendocument.presentation",
	".ods":  "application/vnd.oasis.opendocument.spreadsheet",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".heic": "image/heic",
	".heif": "image/heif",
	".mp4":  "video/mp4",
	".mpeg": "video/mpeg",
	".mpg":  "video/mpg",
	".mov":  "video/mov",
	".avi":  "video/avi",
	".flv":  "video/x-flv",
	".webm": "video/webm",
	".wmv":  "video/wmv",
	".3gp":  "video/3gpp",
	".3gpp": "video/3gpp",
}

var asfMagic = []byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11, 0xa6, 0xd9, 0x00, 0xaa, 0x00, 0x62, 0xce, 0x6c}

// DetectMIMEType names the media type of inline bytes. A known file extension
// on name wins, since text formats such as Markdown and CSV cannot be told
// apart by content; otherwise the bytes are sniffed with
// http.DetectContentType and common container signatures. Parameters such as
// charset are removed. The result is UnknownMIMEType when nothing matches. The
// extension table is fixed, but sniffed results could change with a Go release.
func DetectMIMEType(data []byte, name string) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := extensionTypes[ext]; ok {
		return t
	}
	detected := http.DetectContentType(data)
	if t, _, err := mime.ParseMediaType(detected); err == nil {
		detected = t
	}
	if detected == UnknownMIMEType {
		if t := sniffContainer(data); t != "" {
			return t
		}
	}
	return detected
}

func sniffContainer(data []byte) string {
	// ISO Base Media File Format (MP4, MOV, 3GPP, HEIC, HEIF).
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "heic", "heix", "heim", "heis", "hevc", "hevx":
			return "image/heic"
		case "mif1", "msf1", "heif":
			return "image/heif"
		case "qt  ":
			return "video/mov"
		case "3gp4", "3gp5", "3gp6", "3g2a", "3g2b", "3g2c":
			return "video/3gpp"
		case "isom", "iso2", "mp41", "mp42", "M4V ", "avc1", "dash":
			return "video/mp4"
		}
	}
	if len(data) >= 3 && string(data[:3]) == "FLV" {
		return "video/x-flv"
	}
	if len(data) >= len(asfMagic) && bytes.Equal(data[:len(asfMagic)], asfMagic) {
		return "video/wmv"
	}
	if len(data) >= 4 && data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && (data[3] == 0xba || data[3] == 0xb3) {
		return "video/mpeg"
	}
	return ""
}
