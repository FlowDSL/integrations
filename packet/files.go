package packet

import "time"

// File stores (file-store): file-new, file-read, file-save, file-write.
// Paths are relative to the folder the owner picked when connecting,
// slash-separated (files.CleanPath).

// File content encodings.
const (
	EncodingText   = "text"   // UTF-8 text
	EncodingBase64 = "base64" // any bytes, standard base64
)

// FileAdded is flowdsl/file-new's packet: a file that appeared (or changed)
// in the folder it watches. flowdsl/file-read takes it as it is.
type FileAdded struct {
	Path       string    `json:"path"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modifiedAt"`
}

// FileReadRequested is flowdsl/file-read's input. It has FileAdded's
// fields, so a file-new packet can be read without reshaping; only path is
// used.
type FileReadRequested struct {
	Path       string     `json:"path"`
	Name       string     `json:"name,omitempty"`
	Size       int64      `json:"size,omitempty"`
	ModifiedAt *time.Time `json:"modifiedAt,omitempty"`
}

// FileRead is flowdsl/file-read's output.
type FileRead struct {
	Path       string     `json:"path"`
	Name       string     `json:"name"`
	Size       int64      `json:"size"`
	ModifiedAt *time.Time `json:"modifiedAt,omitempty"`
	Encoding   string     `json:"encoding"`
	Content    string     `json:"content"`
}

// FileSaveRequested is flowdsl/file-save's input: a new file the flow made,
// saved in the folder the flow's settings name. Name is a file name, never a
// path.
type FileSaveRequested struct {
	Name     string `json:"name"`
	Content  string `json:"content"`
	Encoding string `json:"encoding,omitempty"`
}

// FileSaved is flowdsl/file-save's output.
type FileSaved struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Already: the file was there with this content (a retried run), so
	// nothing was written.
	Already bool `json:"already,omitempty"`
}

// FileWriteApproved is flowdsl/file-write's input, after the owner's OK:
// the file to write, anywhere in the connected folder, and whether it may
// replace a file already there.
type FileWriteApproved struct {
	Path           string   `json:"path"`
	Content        string   `json:"content"`
	Encoding       string   `json:"encoding,omitempty"`
	Replace        bool     `json:"replace,omitempty"`
	Approval       Approval `json:"approval"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

// FileWritten is flowdsl/file-write's output.
type FileWritten struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Already bool   `json:"already,omitempty"`
}
