package nodes

import (
	"context"
	"encoding/base64"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/files"
	"github.com/flowdsl/integrations/packet"

	// File store providers register themselves for their provider name.
	_ "github.com/flowdsl/integrations/s3"
	_ "github.com/flowdsl/integrations/sftp"
)

// File store nodes (file-store): file-new is a source the host polls,
// file-read reads one file, file-save adds a new file the flow made to the
// folder its settings name (never replacing one), and file-write writes a
// file the run names, after the owner's OK. Every path stays inside the
// folder the owner picked when connecting (package files).

// fileStore resolves the account and opens its store.
func fileStore(ctx context.Context, d Deps, profileID string) (files.Store, error) {
	a, err := resolve(ctx, d, profileID)
	if err != nil {
		return nil, err
	}
	if a.Kind != connect.KindFileStore {
		return nil, node.NewNodeError(node.ErrCodeValidation, `setting "account" must be a connected file store (SFTP or S3-compatible storage)`, nil)
	}
	st, err := files.Open(ctx, a)
	if err != nil {
		return nil, filesError(ctx, d, profileID, "settings", err)
	}
	return st, nil
}

// filesError turns the files rules' and providers' errors into node errors.
func filesError(ctx context.Context, d Deps, profileID, port string, err error) error {
	var inv *files.InvalidError
	switch {
	case errors.Is(err, files.ErrNotSupported):
		return node.NewNodeError(node.ErrCodePermanent, "no connector for this file store", err)
	case errors.As(err, &inv):
		return node.NewNodeError(node.ErrCodeValidation, "input "+port+": "+inv.Reason, err)
	case errors.Is(err, files.ErrNotFound):
		return node.NewNodeError(node.ErrCodePermanent, "the file or folder is not there", err)
	case errors.Is(err, files.ErrExists):
		return node.NewNodeError(node.ErrCodePermanent, "a different file with that name is already there; nothing was changed", err)
	case errors.Is(err, files.ErrTooLarge):
		return node.NewNodeError(node.ErrCodePermanent, "the file is larger than the step's limit", err)
	case errors.Is(err, files.ErrNotAFile):
		return node.NewNodeError(node.ErrCodePermanent, "the path is a folder or a link, not a file", err)
	case errors.Is(err, files.ErrOutsideRoot):
		return node.NewNodeError(node.ErrCodePermanent, "the path leads outside the connected folder", err)
	case errors.Is(err, files.ErrFolderTooLarge):
		return node.NewNodeError(node.ErrCodePermanent, "the folder has too many entries to list", err)
	case errors.Is(err, files.ErrDenied):
		return node.NewNodeError(node.ErrCodePermanent, "the server or key does not allow this", err)
	case errors.Is(err, egress.ErrBlockedHost), errors.Is(err, egress.ErrNotHTTPS):
		return node.NewNodeError(node.ErrCodePermanent, "the server is not at a public address this host may reach", err)
	}
	var re *egress.RedirectError
	if errors.As(err, &re) {
		return node.NewNodeError(node.ErrCodePermanent, "the storage service redirected the request (wrong endpoint or region?)", err)
	}
	var tmp interface{ Temporary() bool }
	if errors.As(err, &tmp) && tmp.Temporary() {
		var rl interface{ RateLimited() bool }
		if errors.As(err, &rl) && rl.RateLimited() {
			return node.NewNodeError(node.ErrCodeRateLimited, "the storage service is throttling requests", err)
		}
		return node.NewNodeError(node.ErrCodeTemporary, "the storage service failed; try again later", err)
	}
	return classify(ctx, d, profileID, err)
}

// decodeContent turns a packet's content into bytes.
func decodeContent(port, content, encoding string) ([]byte, error) {
	switch encoding {
	case "", packet.EncodingText:
		if !utf8.ValidString(content) {
			return nil, node.NewNodeError(node.ErrCodeValidation, "input "+port+": content is not UTF-8 text", nil)
		}
		return []byte(content), nil
	case packet.EncodingBase64:
		b, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, node.NewNodeError(node.ErrCodeValidation, "input "+port+": content is not base64", nil)
		}
		return b, nil
	}
	return nil, node.NewNodeError(node.ErrCodeValidation, "input "+port+": encoding is text or base64", nil)
}

func folderSetting(s node.Settings, key string) (string, error) {
	f, err := files.CleanPath(s.GetStringOr(key, ""), true)
	if err != nil {
		return "", node.NewNodeError(node.ErrCodeValidation, "setting "+key+": "+err.(*files.InvalidError).Reason, nil)
	}
	return f, nil
}

// ---------------------------------------------------------------- file-new

// FileNew is flowdsl/file-new: new files in one folder of a connected file
// store. It is a source, like MailNew: the host calls Poll every
// PollInterval, starts one run per returned file with it as the FileAdded
// packet, and stores the returned cursor only once those runs are done.
// The first Poll returns no file, only a cursor: a newly connected folder
// starts from what is there.
type FileNew struct {
	deps    Deps
	account string
	folder  string
	opt     files.NewOptions
	every   time.Duration
	now     func() time.Time
}

func (*FileNew) NodeID() string      { return "flowdsl/file-new" }
func (*FileNew) OperationID() string { return "file_new" }

func (h *FileNew) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	if h.folder, err = folderSetting(s, "folder"); err != nil {
		return err
	}
	pattern := s.GetStringOr("pattern", "")
	if err := files.CheckPattern(pattern); err != nil {
		return node.NewNodeError(node.ErrCodeValidation, "setting pattern: "+err.(*files.InvalidError).Reason, nil)
	}
	max, err := intSetting(s, "maxFiles", 20, 1, files.MaxNew)
	if err != nil {
		return err
	}
	age, err := intSetting(s, "minAgeSec", 60, 0, 3600)
	if err != nil {
		return err
	}
	sec, err := intSetting(s, "pollIntervalSec", 300, 60, 86400)
	if err != nil {
		return err
	}
	h.opt = files.NewOptions{Pattern: pattern, MinAge: time.Duration(age) * time.Second, Max: max}
	h.every = time.Duration(sec) * time.Second
	return nil
}

// PollInterval is how often the host should call Poll.
func (h *FileNew) PollInterval() time.Duration { return h.every }

// CursorKey is the key the host stores the cursor under: the folder and
// the name pattern, so two flows on one account that watch the same
// folder for different files keep separate cursors. A host keeps cursors
// per installation (coded's run state is), so two installations never
// share one either.
func (h *FileNew) CursorKey() string { return "files:/" + h.folder + "?" + h.opt.Pattern }

// Poll returns the files new since the stored cursor and the cursor to
// store once they have been handled.
func (h *FileNew) Poll(ctx context.Context) ([]packet.FileAdded, string, error) {
	if h.deps.Cursors == nil {
		return nil, "", node.NewNodeError(node.ErrCodePermanent, "host has no cursor store", nil)
	}
	cur, err := h.deps.Cursors.Get(ctx, h.account, h.CursorKey())
	if err != nil {
		return nil, "", node.NewNodeError(node.ErrCodeTemporary, "read cursor", err)
	}
	st, err := fileStore(ctx, h.deps, h.account)
	if err != nil {
		return nil, "", err
	}
	defer st.Close()
	list, err := st.List(ctx, h.folder)
	if err != nil {
		return nil, "", filesError(ctx, h.deps, h.account, "settings", err)
	}
	now := time.Now
	if h.now != nil {
		now = h.now
	}
	picked, next, err := files.NewSince(list, cur, h.opt, now())
	if err != nil {
		// A cursor this node can't read starts again from now, like a new
		// folder, rather than handing out every file.
		if picked, next, err = files.NewSince(list, "", h.opt, now()); err != nil {
			return nil, "", node.NewNodeError(node.ErrCodePermanent, "cursor", err)
		}
	}
	out := make([]packet.FileAdded, 0, len(picked))
	for _, e := range picked {
		out = append(out, packet.FileAdded{Path: e.Path, Name: e.Name(), Size: e.Size, ModifiedAt: e.ModifiedAt})
	}
	return out, next, nil
}

// Handle is not used for a source node.
func (*FileNew) Handle(context.Context, node.NodeInput) (node.NodeOutput, error) {
	return node.NodeOutput{}, errNotAPacketNode
}

// --------------------------------------------------------------- file-read

// FileRead is flowdsl/file-read: FileReadRequested → FileRead.
type FileRead struct {
	deps     Deps
	account  string
	max      int64
	encoding string
}

func (*FileRead) NodeID() string      { return "flowdsl/file-read" }
func (*FileRead) OperationID() string { return "file_read" }

func (h *FileRead) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	max, err := intSetting(s, "maxBytes", files.DefaultMaxBytes, 1, files.MaxBytes)
	if err != nil {
		return err
	}
	h.max = int64(max)
	h.encoding = s.GetStringOr("encoding", packet.EncodingText)
	if h.encoding != packet.EncodingText && h.encoding != packet.EncodingBase64 {
		return node.NewNodeError(node.ErrCodeValidation, `setting "encoding" is text or base64`, nil)
	}
	return nil
}

func (h *FileRead) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.FileReadRequested](in, "FileReadRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	rel, err := files.CleanPath(req.Path, false)
	if err != nil {
		return node.NodeOutput{}, filesError(ctx, h.deps, h.account, "FileReadRequested", err)
	}
	st, err := fileStore(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	defer st.Close()
	b, e, err := st.Read(ctx, rel, h.max)
	if err != nil {
		return node.NodeOutput{}, filesError(ctx, h.deps, h.account, "FileReadRequested", err)
	}
	out := packet.FileRead{Path: rel, Name: e.Name(), Size: int64(len(b)), Encoding: h.encoding}
	if !e.ModifiedAt.IsZero() {
		t := e.ModifiedAt
		out.ModifiedAt = &t
	}
	if h.encoding == packet.EncodingText {
		if !utf8.Valid(b) {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "the file is not UTF-8 text; read it with encoding base64", nil)
		}
		out.Content = string(b)
	} else {
		out.Content = base64.StdEncoding.EncodeToString(b)
	}
	return emit("FileRead", out)
}

// --------------------------------------------------------------- file-save

// FileSave is flowdsl/file-save: FileSaveRequested → FileSaved. It adds a
// new file to the folder its "folder" setting names, which the owner picks
// when installing the flow; the packet names the file only, never a path.
// A file already there is never replaced: one with the same content is a
// retried run's answer (already), one with other content fails the step.
type FileSave struct {
	deps    Deps
	account string
	folder  string
}

func (*FileSave) NodeID() string      { return "flowdsl/file-save" }
func (*FileSave) OperationID() string { return "file_save" }

func (h *FileSave) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	h.folder, err = folderSetting(s, "folder")
	return err
}

func (h *FileSave) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.FileSaveRequested](in, "FileSaveRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := files.CheckName(req.Name); err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input FileSaveRequested: name is one file name, without / or ..", err)
	}
	data, err := decodeContent("FileSaveRequested", req.Content, req.Encoding)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rel := files.Join(h.folder, req.Name)
	st, err := fileStore(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	defer st.Close()
	s, err := files.Save(ctx, st, rel, data, files.Create)
	if err != nil {
		return node.NodeOutput{}, filesError(ctx, h.deps, h.account, "FileSaveRequested", err)
	}
	return emit("FileSaved", packet.FileSaved{Path: rel, Size: int64(len(data)), Already: s.Already})
}

// -------------------------------------------------------------- file-write

// FileWrite is flowdsl/file-write: FileWriteApproved → FileWritten. It
// writes a file the run names, anywhere in the connected folder, and
// replaces one only when the approved packet says so. It refuses a packet
// without the owner's approval or an idempotency key before it opens the
// store.
type FileWrite struct {
	deps    Deps
	account string
}

func (*FileWrite) NodeID() string      { return "flowdsl/file-write" }
func (*FileWrite) OperationID() string { return "file_write" }

func (h *FileWrite) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *FileWrite) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "FileWriteApproved", func(r packet.FileWriteApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	rel, err := files.CleanPath(req.Path, false)
	if err != nil {
		return node.NodeOutput{}, filesError(ctx, h.deps, h.account, "FileWriteApproved", err)
	}
	data, err := decodeContent("FileWriteApproved", req.Content, req.Encoding)
	if err != nil {
		return node.NodeOutput{}, err
	}
	st, err := fileStore(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	defer st.Close()
	mode := files.Create
	if req.Replace {
		mode = files.Replace
	}
	s, err := files.Save(ctx, st, rel, data, mode)
	if err != nil {
		return node.NodeOutput{}, filesError(ctx, h.deps, h.account, "FileWriteApproved", err)
	}
	return emit("FileWritten", packet.FileWritten{Path: rel, Size: int64(len(data)), Already: s.Already})
}
