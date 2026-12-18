package content

import "testing"

func TestDetectMIMEType(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n")
	for _, tc := range []struct {
		name string
		data []byte
		file string
		want string
	}{
		{name: "pdf bytes", data: []byte("%PDF-1.7"), want: "application/pdf"},
		{name: "png bytes", data: png, want: "image/png"},
		{name: "jpeg bytes", data: []byte("\xff\xd8\xff"), want: "image/jpeg"},
		{name: "text strips charset", data: []byte("hello"), want: "text/plain"},
		{
			name: "markdown by extension",
			data: []byte("# Title"),
			file: "notes.MD",
			want: "text/markdown",
		},
		{name: "csv by extension", data: []byte("a,b"), file: "t.csv", want: "text/csv"},
		{name: "docx by extension", data: []byte("PK\x03\x04"), file: "report.docx", want: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{name: "pptx by extension", data: []byte("PK\x03\x04"), file: "deck.pptx", want: "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{name: "xlsx by extension", data: []byte("PK\x03\x04"), file: "sheet.xlsx", want: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{name: "odt by extension", data: []byte("PK\x03\x04"), file: "notes.odt", want: "application/vnd.oasis.opendocument.text"},
		{name: "doc by extension", data: []byte{0xd0, 0xcf, 0x11, 0xe0}, file: "legacy.doc", want: "application/msword"},
		{name: "heic bytes", data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}, want: "image/heic"},
		{name: "heif bytes", data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1'}, want: "image/heif"},
		{name: "mp4 bytes", data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}, want: "video/mp4"},
		{name: "mov bytes", data: []byte{0, 0, 0, 20, 'f', 't', 'y', 'p', 'q', 't', ' ', ' '}, want: "video/mov"},
		{name: "3gp bytes", data: []byte{0, 0, 0, 20, 'f', 't', 'y', 'p', '3', 'g', 'p', '4'}, want: "video/3gpp"},
		{name: "flv bytes", data: []byte("FLV\x01\x05"), want: "video/x-flv"},
		{name: "mpeg bytes", data: []byte{0x00, 0x00, 0x01, 0xba}, want: "video/mpeg"},
		{name: "extension wins", data: png, file: "x.pdf", want: "application/pdf"},
		{
			name: "unknown extension falls back",
			data: []byte("%PDF-1.7"),
			file: "report.bin",
			want: "application/pdf",
		},
		{name: "unknown", data: []byte{0, 1, 2}, want: UnknownMIMEType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectMIMEType(tc.data, tc.file); got != tc.want {
				t.Fatalf("DetectMIMEType = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCitationLocation(t *testing.T) {
	valid := []CitationLocation{
		{Unit: LocationChar, Start: 0, End: 10},
		{RequestDocumentIndex: 2, Unit: LocationPage, Start: 1, End: 2},
	}
	for _, l := range valid {
		if err := l.Validate(); err != nil {
			t.Fatalf("%+v: %v", l, err)
		}
	}
	invalid := []CitationLocation{
		{Unit: "block", Start: 0, End: 1},
		{Unit: LocationChar, Start: 5, End: 4},
		{Unit: LocationPage, Start: 0, End: 1},
		{RequestDocumentIndex: -1, Unit: LocationChar},
	}
	for _, l := range invalid {
		if l.Validate() == nil {
			t.Fatalf("%+v validated", l)
		}
	}

	b := TextBlock("cited")
	b.Text.Citations = []Citation{{Location: &valid[0]}}
	clone := b.Clone()
	clone.Text.Citations[0].Location.End = 99
	if b.Text.Citations[0].Location.End != 10 {
		t.Fatal("Clone shared the citation location")
	}
	b.Text.Citations[0].Location = &invalid[0]
	if b.Validate() == nil {
		t.Fatal("block with an invalid location validated")
	}
}
