package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"devflow-backend/internal/database"
	"devflow-backend/internal/git"
	"devflow-backend/internal/kafka"
	"devflow-backend/internal/models"
	"devflow-backend/internal/repository"

	"github.com/gabriel-vasile/mimetype"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// diffStats computes the number of added and deleted lines between oldText and
// newText using the same Myers-diff engine used by GetPRDiff.  For brand-new
// files pass oldText = "".
func diffStats(oldText, newText string) (adds, dels int) {
	hunks := git.ComputeDiff(oldText, newText, 0)
	for _, h := range hunks {
		for _, l := range h.Lines {
			switch l.Type {
			case models.DiffAddition:
				adds++
			case models.DiffDeletion:
				dels++
			}
		}
	}
	return
}

var ErrFileNotFound = errors.New("file not found")

const treeCacheTTL = 60 * time.Second
const blobCacheTTL = 120 * time.Second

func UploadFile(ctx context.Context, ownerID bson.ObjectID, ownerName string, repoSlug string, req models.UploadFileRequest) (*models.RepoCommit, error) {
	// 1. Resolve repository
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil || repo == nil {
		return nil, ErrRepoNotFound
	}

	branch := req.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}

	// 2. Decode base64 content
	rawContent, err := base64.StdEncoding.DecodeString(req.Content)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 content: %w", err)
	}

	// 3. Compute SHA256 of content
	sum := sha256.Sum256(rawContent)
	sha := fmt.Sprintf("%x", sum)

	// 4. Detect MIME type
	mime := mimetype.Detect(rawContent)
	mimeStr := mime.String()
	encoding := "utf-8"
	if !strings.HasPrefix(mimeStr, "text/") {
		encoding = "binary"
	}

	// 5. Upload content to GridFS
	gridFSName := fmt.Sprintf("%s/%s/%s", repo.ID.Hex(), branch, req.Path)
	gridFSID, err := database.GridFSUpload(ctx, gridFSName, rawContent)
	if err != nil {
		return nil, fmt.Errorf("gridfs upload failed: %w", err)
	}

	// 6. Create commit record
	commitMsg := req.Message
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("Upload %s", path.Base(req.Path))
	}
	commitID := bson.NewObjectID()
	shortHash := commitID.Hex()[:7]

	// Fetch the previous version of this file (if any) to compute a real diff.
	prevContent, _ := repository.GetFileContent(ctx, repo.ID, branch, req.Path)
	uploadAdds, uploadDels := diffStats(prevContent, string(rawContent))

	commit := &models.RepoCommit{
		ID:         commitID,
		RepoID:     repo.ID,
		Branch:     branch,
		Message:    commitMsg,
		AuthorID:   ownerID,
		AuthorName: ownerName,
		ShortHash:  shortHash,
		FilePaths:  []string{req.Path},
		Additions:  uploadAdds,
		Deletions:  uploadDels,
	}
	if err := repository.InsertCommit(ctx, commit); err != nil {
		return nil, err
	}

	// 7. Upsert file metadata in repo_files
	now := time.Now()
	fileMeta := &models.RepoFile{
		RepoID:      repo.ID,
		Path:        req.Path,
		Name:        path.Base(req.Path),
		Dir:         path.Dir(req.Path),
		Size:        int64(len(rawContent)),
		MimeType:    mimeStr,
		Encoding:    encoding,
		SHA:         sha,
		GridFSID:    gridFSID,
		Branch:      branch,
		CommitID:    commitID,
		IsDirectory: false,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := repository.UpsertFile(ctx, fileMeta); err != nil {
		return nil, err
	}

	// 8. Ensure all parent directories are recorded
	if err := ensureDirectories(ctx, repo.ID, branch, req.Path, commitID, now); err != nil {
		return nil, err
	}

	// 9. Invalidate Redis cache for this repo/branch tree and the specific blob
	database.RedisDelPattern(ctx, fmt.Sprintf("tree:%s:%s:*", repo.ID.Hex(), branch))
	database.RedisDelPattern(ctx, fmt.Sprintf("blob:%s:%s:%s", repo.ID.Hex(), branch, req.Path))

	kafka.Publish(ctx, kafka.TopicFileEvents, kafka.FileEvent{
		Type: "file.uploaded", RepoID: repo.ID.Hex(),
		Branch: branch, Path: req.Path,
		ActorID: ownerID.Hex(), ActorName: ownerName,
		Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "file.uploaded", ActorID: ownerID.Hex(), ActorName: ownerName,
		RepoID: repo.ID.Hex(), RepoName: repo.FullName,
		Meta:      map[string]any{"path": req.Path, "branch": branch, "message": commitMsg},
		Timestamp: time.Now(),
	})

	return commit, nil
}

// EditFile updates an existing file in-place (plain-text content) and creates a new commit.
// Unlike UploadFile, the content is received as raw UTF-8 - no base64 decoding needed.
func EditFile(ctx context.Context, ownerID bson.ObjectID, ownerName string, repoSlug string, req models.EditFileRequest) (*models.RepoCommit, error) {
	// 1. Resolve repository
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil || repo == nil {
		return nil, ErrRepoNotFound
	}

	branch := req.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}

	rawContent := []byte(req.Content)

	// 2. Compute SHA256
	sum := sha256.Sum256(rawContent)
	sha := fmt.Sprintf("%x", sum)

	// 3. Detect MIME type
	mime := mimetype.Detect(rawContent)
	mimeStr := mime.String()
	encoding := "utf-8"
	if !strings.HasPrefix(mimeStr, "text/") {
		encoding = "binary"
	}

	// 4. Upload new version to GridFS (overwrites via named key)
	gridFSName := fmt.Sprintf("%s/%s/%s", repo.ID.Hex(), branch, req.Path)
	gridFSID, err := database.GridFSUpload(ctx, gridFSName, rawContent)
	if err != nil {
		return nil, fmt.Errorf("gridfs upload failed: %w", err)
	}

	// 5. Build commit message
	commitMsg := req.Message
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("Edit %s", path.Base(req.Path))
	}
	commitID := bson.NewObjectID()
	shortHash := commitID.Hex()[:7]

	// Fetch the previous version of this file to compute a real diff.
	// EditFile always overwrites an existing file, but defensively handle
	// the case where it may not exist yet (e.g. race or manual creation).
	prevContent, _ := repository.GetFileContent(ctx, repo.ID, branch, req.Path)
	editAdds, editDels := diffStats(prevContent, string(rawContent))

	commit := &models.RepoCommit{
		ID:         commitID,
		RepoID:     repo.ID,
		Branch:     branch,
		Message:    commitMsg,
		AuthorID:   ownerID,
		AuthorName: ownerName,
		ShortHash:  shortHash,
		FilePaths:  []string{req.Path},
		Additions:  editAdds,
		Deletions:  editDels,
	}
	if err := repository.InsertCommit(ctx, commit); err != nil {
		return nil, err
	}

	// 6. Upsert file metadata
	now := time.Now()
	fileMeta := &models.RepoFile{
		RepoID:      repo.ID,
		Path:        req.Path,
		Name:        path.Base(req.Path),
		Dir:         path.Dir(req.Path),
		Size:        int64(len(rawContent)),
		MimeType:    mimeStr,
		Encoding:    encoding,
		SHA:         sha,
		GridFSID:    gridFSID,
		Branch:      branch,
		CommitID:    commitID,
		IsDirectory: false,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := repository.UpsertFile(ctx, fileMeta); err != nil {
		return nil, err
	}

	// 7. Ensure parent directories exist
	if err := ensureDirectories(ctx, repo.ID, branch, req.Path, commitID, now); err != nil {
		return nil, err
	}

	// 8. Invalidate Redis cache
	database.RedisDelPattern(ctx, fmt.Sprintf("tree:%s:%s:*", repo.ID.Hex(), branch))
	database.RedisDelPattern(ctx, fmt.Sprintf("blob:%s:%s:%s", repo.ID.Hex(), branch, req.Path))

	kafka.Publish(ctx, kafka.TopicFileEvents, kafka.FileEvent{
		Type: "file.edited", RepoID: repo.ID.Hex(),
		Branch: branch, Path: req.Path,
		ActorID: ownerID.Hex(), ActorName: ownerName,
		Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "file.edited", ActorID: ownerID.Hex(), ActorName: ownerName,
		RepoID: repo.ID.Hex(), RepoName: repo.FullName,
		Meta:      map[string]any{"path": req.Path, "branch": branch, "message": commitMsg},
		Timestamp: time.Now(),
	})

	return commit, nil
}

// ensureDirectories upserts a directory entry for every parent path of filePath.
func ensureDirectories(ctx context.Context, repoID bson.ObjectID, branch, filePath string, commitID bson.ObjectID, now time.Time) error {
	dir := path.Dir(filePath)
	for dir != "." && dir != "/" && dir != "" {
		dirMeta := &models.RepoFile{
			RepoID:      repoID,
			Path:        dir,
			Name:        path.Base(dir),
			Dir:         path.Dir(dir),
			Branch:      branch,
			CommitID:    commitID,
			IsDirectory: true,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := repository.UpsertFile(ctx, dirMeta); err != nil {
			return err
		}
		dir = path.Dir(dir)
	}
	return nil
}

// GetTree returns the file listing for a given directory path in the repo
func GetTree(ctx context.Context, ownerID bson.ObjectID, repoSlug, branch, dirPath string) ([]models.FileTreeEntry, error) {
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil {
		return nil, ErrRepoNotFound
	}
	if branch == "" {
		branch = repo.DefaultBranch
	}

	// Normalise dirPath
	if dirPath == "" || dirPath == "/" {
		dirPath = "."
	}

	// Check Redis Cache
	cacheKey := fmt.Sprintf("tree:%s:%s:%s", repo.ID.Hex(), branch, dirPath)
	if cached, ok := database.RedisGet(ctx, cacheKey); ok {
		var entries []models.FileTreeEntry
		if err := json.Unmarshal([]byte(cached), &entries); err == nil {
			return entries, nil
		}
	}

	// Fetch from DB
	files, err := repository.FindFilesByDir(ctx, repo.ID, branch, dirPath)
	if err != nil {
		return nil, err
	}

	// Get last commit for each file
	commits, _ := repository.FindCommitsByRepo(ctx, repo.ID, branch, 1)
	var lastCommit *models.CommitSummary
	if len(commits) > 0 {
		c := commits[0]
		lastCommit = &models.CommitSummary{
			Hash:    c.ShortHash,
			Message: c.Message,
			Author:  c.AuthorName,
			Date:    c.CreatedAt,
		}
	}

	entries := make([]models.FileTreeEntry, 0, len(files))
	for _, f := range files {
		t := "file"
		if f.IsDirectory {
			t = "dir"
		}
		entries = append(entries, models.FileTreeEntry{
			Name:       f.Name,
			Path:       f.Path,
			Type:       t,
			Size:       f.Size,
			MimeType:   f.MimeType,
			SHA:        f.SHA,
			LastCommit: lastCommit,
		})
	}

	// Store in Redis
	if data, err := json.Marshal(entries); err == nil {
		database.RedisSet(ctx, cacheKey, string(data), treeCacheTTL)
	}

	return entries, nil
}

// GetBlob returns the raw file content for a given path
func GetBlob(ctx context.Context, ownerID bson.ObjectID, repoSlug, branch, filePath string) ([]byte, *models.RepoFile, error) {
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil {
		return nil, nil, ErrRepoNotFound
	}
	if branch == "" {
		branch = repo.DefaultBranch
	}

	// Check Redis blob cache
	cacheKey := fmt.Sprintf("blob:%s:%s:%s", repo.ID.Hex(), branch, filePath)
	if cached, ok := database.RedisGet(ctx, cacheKey); ok {
		meta, _ := repository.FindFileByPath(ctx, repo.ID, branch, filePath)
		return []byte(cached), meta, nil
	}

	// Fetch file metadata from DB
	meta, err := repository.FindFileByPath(ctx, repo.ID, branch, filePath)
	if err != nil {
		return nil, nil, ErrFileNotFound
	}

	// Fetch binary content from GridFS
	content, err := database.GridFSDownload(ctx, meta.GridFSID)
	if err != nil {
		return nil, nil, fmt.Errorf("gridfs download failed: %w", err)
	}

	// Legacy-data guard: if content is a JSON success envelope (from an old bug
	// where the CLI stored the HTTP response body instead of raw file bytes),
	// transparently unwrap the inner "content" field so the viewer shows source.
	content = unwrapLegacyEnvelope(content)

	// Only cache text files in Redis
	if meta.Encoding == "utf-8" {
		database.RedisSet(ctx, cacheKey, string(content), blobCacheTTL)
	}

	return content, meta, nil
}

// GetCommits returns recent commits for a repo branch
func GetCommits(ctx context.Context, ownerID bson.ObjectID, repoSlug, branch string, limit int64) ([]models.RepoCommit, error) {
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil {
		return nil, ErrRepoNotFound
	}
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	return repository.FindCommitsByRepo(ctx, repo.ID, branch, limit)
}

// unwrapLegacyEnvelope detects files that were accidentally stored as the
// full HTTP JSON success envelope ({"success":true,"data":{"content":"..."}})
// instead of raw bytes, and returns the inner content field so the viewer
// always displays source code rather than JSON.
func unwrapLegacyEnvelope(raw []byte) []byte {
	if len(raw) == 0 || raw[0] != '{' {
		return raw
	}
	var envelope struct {
		Success bool `json:"success"`
		Data    *struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return raw
	}
	if !envelope.Success || envelope.Data == nil {
		return raw
	}
	return []byte(envelope.Data.Content)
}
