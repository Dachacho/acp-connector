package httpapi

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

// Image attachment bounds. Keep these in sync with the web composer's
// client-side validation so the server is the authority but the UI fails fast.
const (
	maxAttachments          = 4
	maxAttachmentBytes      = 5 << 20  // 5 MiB decoded per image
	maxTotalAttachmentBytes = 12 << 20 // 12 MiB decoded per message
	// maxSendMessageBody leaves room for 12 MiB of base64 (~16 MiB) plus JSON
	// framing and prompt text while keeping every other route at 2 MiB.
	maxSendMessageBody = 18 << 20

	attachmentPromptFallback = "Analyze the attached image."
	attachmentTitleFallback  = "Image attachment"
)

// imageExtensions maps the accepted MIME types to the extension written to disk.
var imageExtensions = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// attachmentInput is one image in a POST /api/threads/{id}/messages body. Data
// is base64, optionally wrapped in a `data:<mime>;base64,` URI.
type attachmentInput struct {
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// attachmentsPath returns the per-thread directory. threadID is validated so a
// path value can never escape the attachments root.
func (s *Server) attachmentsPath(threadID string) (string, error) {
	if !safePathElement(threadID) {
		return "", errors.New("invalid thread id")
	}
	return filepath.Join(s.attachmentsDir, threadID), nil
}

func safePathElement(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\`) && filepath.Base(name) == name
}

func newAttachmentID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "att_" + strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return "att_" + hex.EncodeToString(raw[:])
}

// persistAttachments validates and writes image bytes under
// <attachmentsDir>/<threadID>/, returning store rows ready for AppendMessage.
// On any failure the files written so far are removed so a rejected message
// leaves nothing behind.
func (s *Server) persistAttachments(threadID string, inputs []attachmentInput) ([]store.Attachment, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	if len(inputs) > maxAttachments {
		return nil, fmt.Errorf("too many images (max %d)", maxAttachments)
	}

	dir, err := s.attachmentsPath(threadID)
	if err != nil {
		return nil, err
	}
	if s.attachmentsDir == "" {
		return nil, errors.New("attachment storage is not configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create attachment directory: %w", err)
	}

	out := make([]store.Attachment, 0, len(inputs))
	total := 0
	for _, in := range inputs {
		mimeType, data, err := decodeAttachment(in)
		if err != nil {
			s.removeAttachmentFiles(out)
			return nil, err
		}
		if len(data) > maxAttachmentBytes {
			s.removeAttachmentFiles(out)
			return nil, fmt.Errorf("image %q is larger than %d MiB", attachmentName(in.Name), maxAttachmentBytes>>20)
		}
		total += len(data)
		if total > maxTotalAttachmentBytes {
			s.removeAttachmentFiles(out)
			return nil, fmt.Errorf("attachments exceed %d MiB total", maxTotalAttachmentBytes>>20)
		}
		if !allowedImageMime(mimeType) {
			s.removeAttachmentFiles(out)
			return nil, fmt.Errorf("unsupported image type %q (allowed: png, jpeg, webp, gif)", mimeType)
		}
		detected := normalizeImageMime(http.DetectContentType(data))
		if detected == "" || detected != mimeType {
			s.removeAttachmentFiles(out)
			return nil, fmt.Errorf("image %q content does not match declared type %q", attachmentName(in.Name), mimeType)
		}

		id := newAttachmentID()
		relPath := filepath.Join(threadID, id+imageExtensions[mimeType])
		fullPath := filepath.Join(s.attachmentsDir, relPath)
		if !pathWithin(s.attachmentsDir, fullPath) {
			s.removeAttachmentFiles(out)
			return nil, errors.New("invalid attachment path")
		}
		if err := os.WriteFile(fullPath, data, 0o600); err != nil {
			s.removeAttachmentFiles(out)
			return nil, fmt.Errorf("write attachment: %w", err)
		}
		out = append(out, store.Attachment{
			ID:        id,
			ThreadID:  threadID,
			Name:      attachmentName(in.Name),
			MimeType:  mimeType,
			SizeBytes: int64(len(data)),
			RelPath:   relPath,
			CreatedAt: time.Now().UnixMilli(),
		})
	}
	return out, nil
}

func decodeAttachment(in attachmentInput) (mimeType string, data []byte, err error) {
	mimeType = strings.ToLower(strings.TrimSpace(in.MimeType))
	raw := strings.TrimSpace(in.Data)
	if raw == "" {
		return "", nil, fmt.Errorf("image %q has no data", attachmentName(in.Name))
	}
	if strings.HasPrefix(raw, "data:") {
		if comma := strings.Index(raw, ","); comma > 0 {
			header := raw[len("data:"):comma]
			raw = raw[comma+1:]
			if semicolon := strings.Index(header, ";"); semicolon >= 0 {
				header = header[:semicolon]
			}
			if mimeType == "" {
				mimeType = strings.ToLower(strings.TrimSpace(header))
			}
		}
	}
	raw = strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', '\t', ' ':
			return -1
		default:
			return r
		}
	}, raw)
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", nil, fmt.Errorf("image %q is not valid base64", attachmentName(in.Name))
	}
	return mimeType, decoded, nil
}

// normalizeImageMime folds the few aliases http.DetectContentType may emit.
func normalizeImageMime(value string) string {
	mimeType := strings.ToLower(strings.TrimSpace(value))
	if i := strings.Index(mimeType, ";"); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	switch mimeType {
	case "image/jpg", "image/pjpeg":
		return "image/jpeg"
	}
	if _, ok := imageExtensions[mimeType]; ok {
		return mimeType
	}
	return ""
}

func allowedImageMime(mimeType string) bool {
	_, ok := imageExtensions[mimeType]
	return ok
}

func attachmentName(name string) string {
	clean := filepath.Base(strings.TrimSpace(name))
	clean = strings.TrimSpace(clean)
	if clean == "" || clean == "." || clean == ".." {
		return "image"
	}
	if !utf8.ValidString(clean) {
		return "image"
	}
	if utf8.RuneCountInString(clean) > 120 {
		runes := []rune(clean)
		clean = string(runes[:120])
	}
	return clean
}

// pathWithin reports whether target is inside root (both cleaned absolute-ish).
func pathWithin(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// attachmentURL is the public, auth-aware download path for one attachment.
func attachmentURL(threadID, attachmentID string) string {
	return "/api/threads/" + threadID + "/attachments/" + attachmentID
}

// attachmentMeta converts a stored attachment into the lightweight UI shape.
func attachmentMeta(att store.Attachment) provider.AttachmentMeta {
	return provider.AttachmentMeta{
		ID:       att.ID,
		Name:     att.Name,
		MimeType: att.MimeType,
		URL:      attachmentURL(att.ThreadID, att.ID),
		RelPath:  att.RelPath,
	}
}

func attachmentMetas(atts []store.Attachment) []provider.AttachmentMeta {
	if len(atts) == 0 {
		return nil
	}
	metas := make([]provider.AttachmentMeta, 0, len(atts))
	for _, att := range atts {
		metas = append(metas, attachmentMeta(att))
	}
	return metas
}

// imageAttachments resolves stored rows to absolute disk paths for a provider.
func (s *Server) imageAttachments(atts []store.Attachment) []provider.ImageAttachment {
	if len(atts) == 0 {
		return nil
	}
	images := make([]provider.ImageAttachment, 0, len(atts))
	for _, att := range atts {
		fullPath := filepath.Join(s.attachmentsDir, att.RelPath)
		if !pathWithin(s.attachmentsDir, fullPath) {
			continue
		}
		images = append(images, provider.ImageAttachment{
			ID:       att.ID,
			Name:     att.Name,
			MimeType: att.MimeType,
			Path:     fullPath,
		})
	}
	return images
}

// removeAttachmentFiles deletes the on-disk bytes of attachments that were never
// committed to a message (rejected sends, removed queue items).
func (s *Server) removeAttachmentFiles(atts []store.Attachment) {
	for _, att := range atts {
		if att.RelPath == "" || s.attachmentsDir == "" {
			continue
		}
		fullPath := filepath.Join(s.attachmentsDir, att.RelPath)
		if !pathWithin(s.attachmentsDir, fullPath) {
			continue
		}
		_ = os.Remove(fullPath)
	}
}

// removeThreadAttachments deletes every file belonging to a thread.
func (s *Server) removeThreadAttachments(threadID string) {
	dir, err := s.attachmentsPath(threadID)
	if err != nil || s.attachmentsDir == "" {
		return
	}
	if !pathWithin(s.attachmentsDir, dir) {
		return
	}
	_ = os.RemoveAll(dir)
}

// decorateMessages fills the client-facing URL on every returned attachment.
func (s *Server) decorateMessages(messages []store.Message) {
	for i := range messages {
		for j := range messages[i].Attachments {
			att := &messages[i].Attachments[j]
			att.URL = attachmentURL(att.ThreadID, att.ID)
		}
	}
}

// queuedAttachment resolves an attachment that is still waiting in a queue (its
// message row does not exist yet).
func (s *Server) queuedAttachment(threadID, attachmentID string) (store.Attachment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[threadID]
	if q == nil {
		return store.Attachment{}, false
	}
	for _, item := range q.items {
		for _, meta := range item.Attachments {
			if meta.ID != attachmentID {
				continue
			}
			return store.Attachment{
				ID:       meta.ID,
				ThreadID: threadID,
				Name:     meta.Name,
				MimeType: meta.MimeType,
				RelPath:  meta.RelPath,
			}, true
		}
	}
	return store.Attachment{}, false
}

// handleGetAttachment implements GET /api/threads/{id}/attachments/{aid}.
func (s *Server) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	attachmentID := r.PathValue("aid")
	att, err := s.store.GetAttachment(threadID, attachmentID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			writeStoreError(w, err, "attachment not found")
			return
		}
		// A queued prompt's bytes exist on disk before its message row is
		// created, so serve them from the in-memory queue until dispatch.
		queued, ok := s.queuedAttachment(threadID, attachmentID)
		if !ok {
			writeError(w, http.StatusNotFound, "attachment not found")
			return
		}
		att = queued
	}

	fullPath := filepath.Join(s.attachmentsDir, att.RelPath)
	if s.attachmentsDir == "" || !pathWithin(s.attachmentsDir, fullPath) {
		writeError(w, http.StatusNotFound, "attachment not found")
		return
	}
	file, err := os.Open(fullPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "attachment not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "attachment not found")
		return
	}

	w.Header().Set("Content-Type", att.MimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, att.Name, info.ModTime(), file)
}
