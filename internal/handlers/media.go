package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/pkg/whatsapp"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// messageMediaURL returns the URL a client can fetch the message's media from, or an
// empty string when the message carries no media. Message.MediaURL is a storage-relative
// path and is not fetchable on its own, so the authenticated /api/media/{message_id}
// endpoint is published instead. The result is relative to the deployment's base path
// (see internal/frontend.Handler), which the server does not know here — browser clients
// must prefix window.__BASE_PATH__ rather than using this value verbatim.
func messageMediaURL(msg *models.Message) string {
	if msg.MediaURL == "" {
		return ""
	}
	return "/api/media/" + msg.ID.String()
}

// getMediaStoragePath returns the base path for media storage
func (a *App) getMediaStoragePath() string {
	basePath := a.Config.Storage.LocalPath
	if basePath == "" {
		basePath = "./media"
	}
	return basePath
}

// ensureMediaDir ensures the media directory exists
func (a *App) ensureMediaDir(subdir string) error {
	path := filepath.Join(a.getMediaStoragePath(), subdir)
	return os.MkdirAll(path, 0755)
}

// getExtensionFromMimeType returns file extension based on mime type
func getExtensionFromMimeType(mimeType string) string {
	switch {
	case strings.HasPrefix(mimeType, "image/jpeg"):
		return ".jpg"
	case strings.HasPrefix(mimeType, "image/png"):
		return ".png"
	case strings.HasPrefix(mimeType, "image/gif"):
		return ".gif"
	case strings.HasPrefix(mimeType, "image/webp"):
		return ".webp"
	case strings.HasPrefix(mimeType, "video/mp4"):
		return ".mp4"
	case strings.HasPrefix(mimeType, "video/3gpp"):
		return ".3gp"
	case strings.HasPrefix(mimeType, "audio/aac"):
		return ".aac"
	case strings.HasPrefix(mimeType, "audio/mp4"):
		return ".m4a"
	case strings.HasPrefix(mimeType, "audio/mpeg"):
		return ".mp3"
	case strings.HasPrefix(mimeType, "audio/amr"):
		return ".amr"
	case strings.HasPrefix(mimeType, "audio/ogg"):
		return ".ogg"
	case strings.HasPrefix(mimeType, "application/pdf"):
		return ".pdf"
	case strings.HasPrefix(mimeType, "application/vnd.ms-powerpoint"):
		return ".ppt"
	case strings.HasPrefix(mimeType, "application/msword"):
		return ".doc"
	case strings.HasPrefix(mimeType, "application/vnd.ms-excel"):
		return ".xls"
	case strings.HasPrefix(mimeType, "application/vnd.openxmlformats-officedocument.wordprocessingml"):
		return ".docx"
	case strings.HasPrefix(mimeType, "application/vnd.openxmlformats-officedocument.spreadsheetml"):
		return ".xlsx"
	case strings.HasPrefix(mimeType, "application/vnd.openxmlformats-officedocument.presentationml"):
		return ".pptx"
	case strings.HasPrefix(mimeType, "text/plain"):
		return ".txt"
	default:
		return ""
	}
}

// DownloadAndSaveMedia downloads media from Meta and saves it locally
// Returns the local file path (relative to media storage) or error
func (a *App) DownloadAndSaveMedia(ctx context.Context, mediaID string, mimeType string, account *whatsapp.Account) (string, error) {
	// Get the media URL from Meta
	mediaURL, err := a.WhatsApp.GetMediaURL(ctx, mediaID, account)
	if err != nil {
		return "", fmt.Errorf("failed to get media URL: %w", err)
	}

	// Download the media content
	data, err := a.WhatsApp.DownloadMedia(ctx, mediaURL, account.AccessToken)
	if err != nil {
		return "", fmt.Errorf("failed to download media: %w", err)
	}

	// Determine file extension
	ext := getExtensionFromMimeType(mimeType)
	if ext == "" {
		ext = ".bin"
	}

	// Generate unique filename
	filename := uuid.New().String() + ext

	// Determine subdirectory based on media type
	subdir := mediaSubdirFromMimeType(mimeType)

	return a.saveMediaBytes(ctx, subdir, filename, mimeType, data)
}

// mediaSubdirFromMimeType maps a MIME type to its storage subdirectory.
func mediaSubdirFromMimeType(mimeType string) string {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return "images"
	case strings.HasPrefix(mimeType, "video/"):
		return "videos"
	case strings.HasPrefix(mimeType, "audio/"):
		return "audio"
	default:
		return "documents"
	}
}

// saveMediaBytes stores media bytes in S3/Cloudflare R2 when configured,
// or on local disk under getMediaStoragePath() otherwise.
func (a *App) saveMediaBytes(ctx context.Context, subdir, filename, contentType string, data []byte) (string, error) {
	if subdir == "" || strings.ContainsAny(subdir, "/\\") || subdir == "." || subdir == ".." {
		return "", fmt.Errorf("invalid media subdirectory %q", subdir)
	}
	if filename == "" || strings.ContainsAny(filename, "/\\") || filename == "." || filename == ".." {
		return "", fmt.Errorf("invalid media filename %q", filename)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	relativeKey := path.Join(subdir, filename)

	if a.S3Client != nil {
		uploadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := a.S3Client.Upload(uploadCtx, relativeKey, bytes.NewReader(data), contentType); err != nil {
			return "", fmt.Errorf("failed to upload media to object storage: %w", err)
		}
		a.Log.Info("Media uploaded to object storage", "key", relativeKey, "size", len(data))
		return relativeKey, nil
	}

	if err := a.ensureMediaDir(subdir); err != nil {
		return "", fmt.Errorf("failed to create media directory: %w", err)
	}

	filePath := filepath.Join(a.getMediaStoragePath(), subdir, filename)
	if err := os.WriteFile(filePath, data, 0600); err != nil {
		return "", fmt.Errorf("failed to save media file: %w", err)
	}

	relativePath := filepath.Join(subdir, filename)
	a.Log.Info("Media saved", "path", relativePath, "size", len(data))
	return relativePath, nil
}

// readLocalMediaSafe reads a relative media path from local storage while blocking
// directory traversal and symlink attacks.
func (a *App) readLocalMediaSafe(relativePath string) ([]byte, error) {
	cleaned := filepath.Clean(relativePath)
	baseDir, err := filepath.Abs(a.getMediaStoragePath())
	if err != nil {
		return nil, fmt.Errorf("storage configuration error: %w", err)
	}
	fullPath, err := filepath.Abs(filepath.Join(baseDir, cleaned))
	if err != nil || !strings.HasPrefix(fullPath, baseDir+string(os.PathSeparator)) {
		return nil, errInvalidMediaPath
	}

	info, err := os.Lstat(fullPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errInvalidMediaPath
	}

	return os.ReadFile(fullPath)
}

var errInvalidMediaPath = errors.New("invalid file path")

// readMediaBytes reads media from S3/Cloudflare R2 (when configured, with safe local fallback
// for pre-existing local files) or from local disk.
func (a *App) readMediaBytes(ctx context.Context, relativePath string) ([]byte, error) {
	// Reject traversal segments regardless of storage backend
	normalized := strings.ReplaceAll(strings.TrimSpace(relativePath), "\\", "/")
	if normalized == "" || strings.HasPrefix(normalized, "/") {
		return nil, errInvalidMediaPath
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return nil, errInvalidMediaPath
		}
	}

	if a.S3Client != nil {
		dlCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		data, err := a.S3Client.Download(dlCtx, normalized)
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		// Fall back to local disk in case the file predates S3/R2 enablement
		localData, localErr := a.readLocalMediaSafe(relativePath)
		if localErr == nil {
			return localData, nil
		}
		return nil, err
	}

	return a.readLocalMediaSafe(relativePath)
}

// serveMediaBytes writes media bytes with security headers (nosniff, private cache,
// and attachment disposition for non-previewable/unknown types).
func serveMediaBytes(r *fastglue.Request, relativePath, overrideMimeType string, data []byte) {
	contentType := overrideMimeType
	if contentType == "" {
		ext := strings.ToLower(filepath.Ext(relativePath))
		contentType = contentTypeFromExtension(ext)
	}

	r.RequestCtx.Response.Header.Set("Content-Type", contentType)
	r.RequestCtx.Response.Header.Set("X-Content-Type-Options", "nosniff")
	r.RequestCtx.Response.Header.Set("Cache-Control", "private, max-age=3600")
	if contentType == "application/octet-stream" || strings.HasPrefix(contentType, "text/html") || strings.Contains(contentType, "svg") {
		r.RequestCtx.Response.Header.Set("Content-Disposition", "attachment")
	}
	r.RequestCtx.SetBody(data)
}

func contentTypeFromExtension(ext string) string {
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	case ".3gp":
		return "video/3gpp"
	case ".mp3":
		return "audio/mpeg"
	case ".aac":
		return "audio/aac"
	case ".m4a":
		return "audio/mp4"
	case ".ogg":
		return "audio/ogg"
	case ".amr":
		return "audio/amr"
	case ".pdf":
		return "application/pdf"
	case ".doc":
		return "application/msword"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xls":
		return "application/vnd.ms-excel"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".txt":
		return "text/plain"
	default:
		return "application/octet-stream"
	}
}

// ServeMedia serves media files from local storage
// Only authorized users who have access to the message can view the media
func (a *App) ServeMedia(r *fastglue.Request) error {
	// Get auth context
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Get the message ID from URL parameter
	messageIDStr := r.RequestCtx.UserValue("message_id").(string)
	messageID, err := uuid.Parse(messageIDStr)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid message ID", nil, "")
	}

	// Find the message and verify access
	message, err := findByIDAndOrg[models.Message](a.DB, r, messageID, orgID, "Message")
	if err != nil {
		return nil
	}

	// Users without contacts:read permission can only access media from contacts
	// assigned to them — the persistent owner or an active transfer assigned
	// directly to them (via scopeAssignedContact) — or from contacts with an
	// active team transfer where the user is a team member.
	if !a.HasPermission(userID, models.ResourceContacts, models.ActionRead, orgID) {
		var contact models.Contact
		q := a.scopeAssignedContact(a.DB.Where("id = ? AND organization_id = ?", message.ContactID, orgID), userID, orgID)
		if err := q.First(&contact).Error; err != nil {
			// Not owner / not directly assigned — check team membership via active transfer
			var transfer models.AgentTransfer
			if err := a.DB.Where("contact_id = ? AND organization_id = ? AND status = ? AND team_id IS NOT NULL",
				message.ContactID, orgID, models.TransferStatusActive).First(&transfer).Error; err != nil {
				return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Access denied", nil, "")
			}
			var count int64
			a.DB.Model(&models.TeamMember{}).Where("team_id = ? AND user_id = ?", transfer.TeamID, userID).Count(&count)
			if count == 0 {
				return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Access denied", nil, "")
			}
		}
	}

	// Check if message has media
	if message.MediaURL == "" {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "No media found", nil, "")
	}

	data, err := a.readMediaBytes(r.RequestCtx, message.MediaURL)
	if err != nil {
		if errors.Is(err, errInvalidMediaPath) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid file path", nil, "")
		}
		if errors.Is(err, os.ErrNotExist) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "File not found", nil, "")
		}
		a.Log.Error("Failed to read media file", "path", message.MediaURL, "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to read file", nil, "")
	}

	serveMediaBytes(r, message.MediaURL, "", data)
	return nil
}
