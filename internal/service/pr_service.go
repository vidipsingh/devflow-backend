package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"devflow-backend/internal/database"
	"devflow-backend/internal/git"
	"devflow-backend/internal/kafka"
	"devflow-backend/internal/models"
	"devflow-backend/internal/repository"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var (
	ErrPRNotFound     = errors.New("pull request not found")
	ErrPRForbidden    = errors.New("not authorized")
	ErrPRDuplicate    = errors.New("PR already exists for this branch pair")
	ErrPRNotMergeable = errors.New("PR cannot be merged in current state")
)

const prsCacheTTL = 2 * time.Minute

// ListMyPRs returns paginated PRs across ALL repos authored by callerID.
// If repoSlug != "" only that repo is searched.
func ListMyPRs(ctx context.Context, callerID bson.ObjectID, repoSlug, state string, page, limit int64) ([]models.PullRequest, int64, error) {
	prs, total, err := repository.FindPRsByAuthor(ctx, callerID, repoSlug, state, page, limit)
	if err != nil {
		return nil, 0, err
	}
	return prs, total, nil
}

// ListPRs returns PRs for a repo, optionally filtered by state and/or label name.
// When label != "" the Redis cache is bypassed.
func ListPRs(ctx context.Context, callerID bson.ObjectID, repoSlug, state, label string) ([]models.PullRequest, error) {
	repo, err := ResolveRepo(ctx, callerID, repoSlug)
	if err != nil {
		return nil, err
	}
	if label == "" {
		cacheKey := fmt.Sprintf("prs:%s:%s", repo.ID.Hex(), state)
		if cached, ok := database.RedisGet(ctx, cacheKey); ok {
			var prs []models.PullRequest
			if err := json.Unmarshal([]byte(cached), &prs); err == nil {
				return prs, nil
			}
		}
	}
	prs, err := repository.FindPRsRepo(ctx, repo.ID, state, label)
	if err != nil {
		return nil, err
	}
	if label == "" {
		cacheKey := fmt.Sprintf("prs:%s:%s", repo.ID.Hex(), state)
		if data, err := json.Marshal(prs); err == nil {
			database.RedisSet(ctx, cacheKey, string(data), prsCacheTTL)
		}
	}
	return prs, nil
}

func CreatePR(ctx context.Context, ownerID bson.ObjectID, ownerName, repoSlug string, req models.CreatePRRequest) (*models.PullRequest, error) {
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil || repo == nil {
		return nil, ErrRepoNotFound
	}

	// Resolve head repo
	headRepo := repo
	headOwnerName := ownerName
	if req.HeadRepoID != nil && *req.HeadRepoID != "" {
		headID, err := bson.ObjectIDFromHex(*req.HeadRepoID)
		if err != nil {
			return nil, errors.New("invalid headRepoId")
		}
		hr, err := repository.FindRepoByID(ctx, headID)
		if err != nil || hr == nil {
			return nil, errors.New("head repository not found")
		}
		headRepo = hr
		// fetch head owner username
		if u, err := repository.FindUserByIDRaw(context.Background(), hr.OwnerID.Hex()); err == nil && u != nil {
			headOwnerName = u.Username
		}
	}

	number, err := repository.NextPRNumber(ctx, repo.ID)
	if err != nil {
		return nil, err
	}

	// Leave ChangedFiles empty so GetPRDiff always uses the reliable branch-level
	// SHA-scan fallback.  The commit ShortHash comparison is unreliable because
	// ShortHashes are random ObjectID prefixes, not content hashes.
	pr := &models.PullRequest{
		Number:     number,
		RepoID:     repo.ID,
		RepoSlug:   repoSlug,
		Title:      req.Title,
		Body:       req.Body,
		State:      "open",
		HeadBranch: req.HeadBranch,
		HeadRepoID: func() *bson.ObjectID {
			if headRepo.ID != repo.ID {
				id := headRepo.ID
				return &id
			}
			return nil
		}(),
		HeadOwnerName: headOwnerName,
		BaseBranch:    req.BaseBranch,
		AuthorID:      ownerID,
		AuthorName:    ownerName,
		Labels:        req.Labels,
		Comments:      []models.PRComment{},
		IsDraft:       req.IsDraft,
		IsMergeable:   true,
		ChangedFiles:  []string{},
		Additions:     0,
		Deletions:     0,
	}

	if err := repository.InsertPR(ctx, pr); err != nil {
		return nil, err
	}
	database.RedisDelPattern(ctx, fmt.Sprintf("prs:%s:*", repo.ID.Hex()))

	kafka.Publish(ctx, kafka.TopicPREvents, kafka.PREvent{
		Type: "pr.created", PRNumber: pr.Number, PRTitle: pr.Title,
		RepoID: repo.ID.Hex(), RepoSlug: repoSlug, FullName: repo.FullName,
		AuthorID: ownerID.Hex(), AuthorName: ownerName,
		ActorID: ownerID.Hex(), ActorName: ownerName, Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "pr.created", ActorID: ownerID.Hex(), ActorName: ownerName,
		RepoID: repo.ID.Hex(), RepoName: repo.FullName,
		Meta:      map[string]any{"prNumber": pr.Number, "title": pr.Title},
		Timestamp: time.Now(),
	})

	_ = repository.IncrementRepoStat(ctx, repo.ID, "openPRs", 1)
	return pr, nil
}

func GetPR(ctx context.Context, callerID bson.ObjectID, repoSlug string, number int) (*models.PullRequest, error) {
	repo, err := ResolveRepo(ctx, callerID, repoSlug)
	if err != nil {
		return nil, err
	}
	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil {
		return nil, ErrPRNotFound
	}
	return pr, nil
}

func UpdatePR(ctx context.Context, ownerID bson.ObjectID, repoSlug string, number int, req models.UpdatePRRequest) (*models.PullRequest, error) {
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil || repo == nil {
		return nil, ErrRepoNotFound
	}
	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil {
		return nil, ErrPRNotFound
	}
	if pr.AuthorID != ownerID {
		return nil, ErrPRNotFound
	}

	upd := bson.M{}
	if req.Title != nil {
		upd["title"] = *req.Title
	}
	if req.Body != nil {
		upd["body"] = *req.Body
	}
	if req.State != nil {
		upd["state"] = *req.State
		if *req.State == "closed" {
			now := time.Now()
			upd["closedAt"] = now
			_ = repository.IncrementRepoStat(ctx, repo.ID, "openPRs", -1)
		}
	}
	if req.IsDraft != nil {
		upd["isDraft"] = *req.IsDraft
	}
	if req.Labels != nil {
		upd["labels"] = req.Labels
	}

	if err := repository.UpdatePR(ctx, pr.ID, upd); err != nil {
		return nil, err
	}
	database.RedisDelPattern(ctx, fmt.Sprintf("prs:%s:*", repo.ID.Hex()))
	return repository.FindPRByNumber(ctx, repo.ID, number)
}

// ResolveInlineThread marks all comments at filePath:lineNumber as resolved.
func ResolveInlineThread(ctx context.Context, callerID bson.ObjectID, repoSlug string, number int, filePath string, lineNumber int) error {
	repo, err := ResolveRepo(ctx, callerID, repoSlug)
	if err != nil || repo == nil {
		return ErrRepoNotFound
	}
	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil || pr == nil {
		return ErrPRNotFound
	}
	return repository.ResolveInlineThread(ctx, pr.ID, filePath, lineNumber)
}

func MergePR(ctx context.Context, callerID bson.ObjectID, repoSlug string, number int, method string) (*models.PullRequest, error) {
	repo, err := ResolveRepo(ctx, callerID, repoSlug)
	if err != nil || repo == nil {
		return nil, ErrRepoNotFound
	}

	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil {
		return nil, ErrPRNotFound
	}
	if pr.State != "open" {
		return nil, ErrPRNotMergeable
	}

	// Allow merge if caller is the base-repo owner/collaborator OR the PR author
	// (the fork owner who opened the cross-repo PR).
	if !HasMergeAccess(callerID, repo) && pr.AuthorID != callerID {
		return nil, ErrPRForbidden
	}

	headRepoID := repo.ID
	if pr.HeadRepoID != nil {
		headRepoID = *pr.HeadRepoID
	}

	// Copy all files from headBranch to baseBranch
	headFiles, err := repository.FindAllFilesByBranch(ctx, headRepoID, pr.HeadBranch)
	if err != nil {
		return nil, fmt.Errorf("failed to read head branch files: %w", err)
	}

	now := time.Now()
	for i := range headFiles {
		headFiles[i].RepoID = repo.ID
		headFiles[i].Branch = pr.BaseBranch
		headFiles[i].UpdatedAt = now
		_ = repository.UpsertFile(ctx, &headFiles[i])
	}

	// Create merge commit
	mergeMsg := fmt.Sprintf("Merge pull requests %d from '%s' from %s into %s", pr.Number, pr.Title, pr.HeadBranch, pr.BaseBranch)
	commitID := bson.NewObjectID()
	commit := &models.RepoCommit{
		ID:        commitID,
		RepoID:    repo.ID,
		Branch:    pr.BaseBranch,
		Message:   mergeMsg,
		AuthorID:  callerID,
		ShortHash: commitID.Hex()[:7],
		FilePaths: pr.ChangedFiles,
		Additions: pr.Additions,
		Deletions: pr.Deletions,
	}
	_ = repository.InsertCommit(ctx, commit)

	// Mark PR merged
	_ = repository.UpdatePR(ctx, pr.ID, bson.M{
		"state":    "merged",
		"mergedAt": now,
		"mergedBy": callerID,
	})
	_ = repository.IncrementRepoStat(ctx, repo.ID, "openPRs", -1)
	database.RedisDelPattern(ctx, fmt.Sprintf("prs:%s:*", repo.ID.Hex()))

	callerName := ""
	if u, err := repository.FindUserByIDRaw(ctx, callerID.Hex()); err == nil && u != nil {
		callerName = u.Username
	}
	kafka.Publish(ctx, kafka.TopicPREvents, kafka.PREvent{
		Type: "pr.merged", PRNumber: pr.Number, PRTitle: pr.Title,
		RepoID: repo.ID.Hex(), RepoSlug: repoSlug, FullName: repo.FullName,
		AuthorID: pr.AuthorID.Hex(), AuthorName: pr.AuthorName,
		ActorID: callerID.Hex(), ActorName: callerName,
		Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "pr.merged", ActorID: callerID.Hex(), ActorName: callerName,
		RepoID: repo.ID.Hex(), RepoName: repo.FullName,
		Meta:      map[string]any{"prNumber": pr.Number, "title": pr.Title},
		Timestamp: time.Now(),
	})

	return repository.FindPRByNumber(ctx, repo.ID, number)
}

func DeletePR(ctx context.Context, ownerID bson.ObjectID, repoSlug string, number int) error {
	repo, err := ResolveRepo(ctx, ownerID, repoSlug)
	if err != nil || repo == nil {
		return ErrRepoNotFound
	}
	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil {
		return ErrPRNotFound
	}
	if pr.AuthorID != ownerID {
		return ErrPRForbidden
	}
	if err := repository.DeletePR(ctx, pr.ID); err != nil {
		return err
	}
	database.RedisDelPattern(ctx, fmt.Sprintf("prs:%s:*", repo.ID.Hex()))
	return nil
}

func AddPRCommentDirect(ctx context.Context, prID bson.ObjectID, c models.PRComment) error {
	return repository.AddPRComment(ctx, prID, c)
}

func UpdatePRCommentDirect(ctx context.Context, prID, commentID bson.ObjectID, body string) error {
	return repository.UpdatePRComment(ctx, prID, commentID, body)
}

func DeletePRCommentDirect(ctx context.Context, prID, commentID bson.ObjectID) error {
	return repository.DeletePRComment(ctx, prID, commentID)
}

// GetPRCommits returns commits on the head branch that are NOT on the base branch.
func GetPRCommits(ctx context.Context, callerID bson.ObjectID, repoSlug string, number int) ([]models.RepoCommit, error) {
	repo, err := ResolveRepo(ctx, callerID, repoSlug)
	if err != nil {
		return nil, ErrRepoNotFound
	}
	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil {
		return nil, ErrPRNotFound
	}

	headRepoID := repo.ID
	if pr.HeadRepoID != nil {
		headRepoID = *pr.HeadRepoID
	}

	headCommits, _ := repository.FindCommitsByRepo(ctx, headRepoID, pr.HeadBranch, 200)
	baseCommits, _ := repository.FindCommitsByRepo(ctx, repo.ID, pr.BaseBranch, 200)

	baseHashes := make(map[string]bool, len(baseCommits))
	for _, c := range baseCommits {
		baseHashes[c.ShortHash] = true
	}

	var result []models.RepoCommit
	for _, c := range headCommits {
		if !baseHashes[c.ShortHash] {
			result = append(result, c)
		}
	}
	if result == nil {
		result = []models.RepoCommit{}
	}
	return result, nil
}

// GetPRDiff computes the unified diff for every file that differs between the
// head branch and the base branch. Strategy (in priority order):
//
//  1. Use PR.ChangedFiles if populated.
//  2. Fall back to scanning ALL files on the head branch and comparing their
//     SHA against the same file on the base branch – this is reliable even when
//     commit ShortHashes never intersect (they're random ObjectID prefixes).
func GetPRDiff(ctx context.Context, callerID bson.ObjectID, repoSlug string, number int) (*models.PRDiffResponse, error) {
	repo, err := ResolveRepo(ctx, callerID, repoSlug)
	if err != nil {
		return nil, ErrRepoNotFound
	}
	pr, err := repository.FindPRByNumber(ctx, repo.ID, number)
	if err != nil {
		return nil, ErrPRNotFound
	}

	headRepoID := repo.ID
	if pr.HeadRepoID != nil {
		headRepoID = *pr.HeadRepoID
	}

	// Always scan all non-directory files on the head branch and compare their
	// SHA against the same path on the base branch.  This is reliable even when
	// PR.ChangedFiles was populated with wrong paths (the commit ShortHash
	// comparison used at PR-creation time is unreliable because ShortHashes are
	// random ObjectID prefixes, not content hashes).
	headFiles, _ := repository.FindAllFilesByBranch(ctx, headRepoID, pr.HeadBranch)
	baseFiles, _ := repository.FindAllFilesByBranch(ctx, repo.ID, pr.BaseBranch)

	// Build a SHA map for the base branch keyed by path.
	baseSHA := make(map[string]string, len(baseFiles))
	for _, f := range baseFiles {
		baseSHA[f.Path] = f.SHA
	}

	seen := make(map[string]bool)
	for _, f := range headFiles {
		if f.Path == ".devflow-branch" {
			continue // skip branch-creation placeholder
		}
		if sha, exists := baseSHA[f.Path]; !exists || sha != f.SHA {
			seen[f.Path] = true
		}
	}
	// Also include files deleted on head (exist on base, absent on head).
	headSHA := make(map[string]bool, len(headFiles))
	for _, f := range headFiles {
		headSHA[f.Path] = true
	}
	for _, f := range baseFiles {
		if !headSHA[f.Path] {
			seen[f.Path] = true
		}
	}

	var pathsToDiff []string
	for p := range seen {
		pathsToDiff = append(pathsToDiff, p)
	}

	resp := &models.PRDiffResponse{
		Files: []models.FileDiff{},
	}

	for _, filePath := range pathsToDiff {
		baseContent, baseErr := repository.GetFileContent(ctx, repo.ID, pr.BaseBranch, filePath)
		headContent, headErr := repository.GetFileContent(ctx, headRepoID, pr.HeadBranch, filePath)

		status := "modified"
		if baseErr != nil {
			status = "added"
			baseContent = ""
		}
		if headErr != nil {
			status = "removed"
			headContent = ""
		}

		hunks := git.ComputeDiff(baseContent, headContent, 3)
		if hunks == nil {
			hunks = []models.DiffHunk{}
		}

		adds, dels := 0, 0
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

		resp.Files = append(resp.Files, models.FileDiff{
			Path:      filePath,
			Status:    status,
			Additions: adds,
			Deletions: dels,
			Hunks:     hunks,
		})
		resp.Additions += adds
		resp.Deletions += dels
	}
	// Persist the computed totals back to the PR document so that the /pulls
	// list page (which reads from MongoDB) always shows up-to-date stats.
	// This is a best-effort fire-and-forget update; diff display is unaffected if it fails.
	changedPaths := make([]string, 0, len(resp.Files))
	for _, f := range resp.Files {
		changedPaths = append(changedPaths, f.Path)
	}
	go func() {
		gctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = repository.UpdatePR(gctx, pr.ID, bson.M{
			"additions":    resp.Additions,
			"deletions":    resp.Deletions,
			"changedFiles": changedPaths,
		})
		database.RedisDelPattern(gctx, fmt.Sprintf("prs:%s:*", repo.ID.Hex()))
	}()

	return resp, nil
}
