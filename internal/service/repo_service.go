package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"devflow-backend/internal/database"
	"devflow-backend/internal/kafka"
	"devflow-backend/internal/models"
	"devflow-backend/internal/repository"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var (
	ErrRepoNotFound   = errors.New("repository not found")
	ErrRepoForbidden  = errors.New("access denied")
	ErrRepoDuplicate  = errors.New("repository name already taken")
	ErrAlreadyStarred = errors.New("already starred")
	ErrNotStarred     = errors.New("not starred")
	ErrAlreadyForked  = errors.New("you already have a fork of this repository")
)

const (
	repoCacheTTL  = 1 * time.Hour
	reposCacheTTL = 5 * time.Minute
)

var slugRe = regexp.MustCompile(`[^a-z0-9\-]`)

func slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, " ", "-")
	return slugRe.ReplaceAllString(s, "")
}

func ListRepositories(ctx context.Context, ownerID bson.ObjectID, visibility string) ([]models.Repository, error) {
	cacheKey := fmt.Sprintf("repos:%s:%s", ownerID.Hex(), visibility)
	if cached, ok := database.RedisGet(ctx, cacheKey); ok {
		var repos []models.Repository
		if err := json.Unmarshal([]byte(cached), &repos); err == nil {
			return repos, nil
		}
	}
	repos, err := repository.FindReposByOwner(ctx, ownerID, visibility)
	if err != nil {
		return nil, err
	}
	if data, err := json.Marshal(repos); err == nil {
		database.RedisSet(ctx, cacheKey, string(data), reposCacheTTL)
	}
	return repos, nil
}

// ListPublicRepositories returns all public repos, optionally filtered by search term.
func ListPublicRepositories(ctx context.Context, search string) ([]models.Repository, error) {
	return repository.FindAllPublicRepos(ctx, search)
}

// ResolveRepo resolves a repository by "owner~slug" or plain "slug" for a given caller.
//
// "owner~slug" form (tilde separator, e.g. "alice~testrepo"):
//   - Converts to fullName "alice/testrepo" and looks up by fullName field directly.
//   - Returns the repo if caller owns it OR it is public; else ErrRepoForbidden.
//
// Plain "slug" form (backward-compat for existing owned-repo routes):
//   - Tries caller-owned first, then falls back to any public repo.
func ResolveRepo(ctx context.Context, callerID bson.ObjectID, slug string) (*models.Repository, error) {
	// ── "owner~slug" form (tilde is URL-safe and never appears in slugs/usernames) ──
	if strings.Contains(slug, "~") {
		// Convert "alice~testrepo" → fullName "alice/testrepo"
		fullName := strings.Replace(slug, "~", "/", 1)
		repo, err := repository.FindRepoByFullName(ctx, fullName)
		if err != nil {
			return nil, err
		}
		if repo == nil {
			return nil, ErrRepoNotFound
		}
		if repo.OwnerID == callerID || repo.Visibility == "public" {
			return repo, nil
		}
		return nil, ErrRepoForbidden
	}

	// ── Plain slug form ───────────────────────────────────────────────────
	// 1. Try caller-owned first (handles both private + public of the caller).
	owned, err := repository.FindRepoByOwnerAndSlug(ctx, callerID, slug)
	if err != nil {
		return nil, err
	}
	if owned != nil {
		return owned, nil
	}
	// 2. Fall back: look for a PUBLIC repo with this slug from any owner.
	pub, err := repository.FindPublicRepoBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if pub != nil {
		return pub, nil
	}
	// 3. Check if there is a private repo (we just can't access it).
	any, err := repository.FindRepoBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if any != nil {
		return nil, ErrRepoForbidden
	}
	// 4. Legacy-name fallback: repos created before slug enforcement may store
	//    the original name (with underscores/uppercase) as slug. Try matching
	//    by name field (case-insensitive) so old repos still resolve.
	byName, err := repository.FindRepoByOwnerAndName(ctx, callerID, slug)
	if err != nil {
		return nil, err
	}
	if byName != nil {
		return byName, nil
	}
	pubByName, err := repository.FindPublicRepoByName(ctx, slug)
	if err != nil {
		return nil, err
	}
	if pubByName != nil {
		return pubByName, nil
	}
	return nil, ErrRepoNotFound
}

func GetRepository(ctx context.Context, callerID bson.ObjectID, slug string) (*models.Repository, error) {
	cacheKey := fmt.Sprintf("repo:%s:%s", callerID.Hex(), slug)
	if cached, ok := database.RedisGet(ctx, cacheKey); ok {
		var repo models.Repository
		if err := json.Unmarshal([]byte(cached), &repo); err == nil {
			return &repo, nil
		}
	}
	repo, err := ResolveRepo(ctx, callerID, slug)
	if err != nil {
		return nil, err
	}
	if data, err := json.Marshal(repo); err == nil {
		database.RedisSet(ctx, cacheKey, string(data), repoCacheTTL)
	}
	return repo, nil
}

func CreateRepository(ctx context.Context, ownerID bson.ObjectID, ownerUsername string, req models.CreateRepoRequest) (*models.Repository, error) {
	slug := slugify(req.Name)
	if slug == "" {
		return nil, errors.New("invalid repository name")
	}

	existing, err := repository.FindRepoByOwnerAndSlug(ctx, ownerID, slug)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, ErrRepoDuplicate
	}

	defaultBranch := req.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	now := time.Now()
	repo := &models.Repository{
		Name:          req.Name,
		Slug:          slug,
		FullName:      fmt.Sprintf("%s/%s", ownerUsername, slug),
		Description:   req.Description,
		OwnerID:       ownerID,
		OwnerType:     "user",
		Visibility:    req.Visibility,
		IsArchived:    false,
		IsFork:        false,
		Stats:         models.RepoStats{},
		DefaultBranch: defaultBranch,
		Branches:      []string{defaultBranch},
		Tags:          []string{},
		Topics:        []string{},
		Collaborators: []models.Collaborator{},
		Settings: models.RepoSettings{
			HasWiki:          true,
			HasIssues:        true,
			HasProjects:      true,
			AllowMergeCommit: true,
			AllowSquashMerge: true,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := repository.CreateRepo(ctx, repo); err != nil {
		return nil, err
	}
	database.RedisDelPattern(ctx, fmt.Sprintf("repos:%s:*", ownerID.Hex()))

	kafka.Publish(ctx, kafka.TopicRepoEvents, kafka.RepoEvent{
		Type: "repo.created", RepoID: repo.ID.Hex(),
		RepoSlug: repo.Slug, FullName: repo.FullName,
		OwnerID: ownerID.Hex(), ActorID: ownerID.Hex(),
		ActorName: ownerUsername, Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "repo.created", ActorID: ownerID.Hex(), ActorName: ownerUsername,
		RepoID: repo.ID.Hex(), RepoName: repo.FullName, Timestamp: time.Now(),
	})
	return repo, nil
}

func UpdateRepository(ctx context.Context, ownerID bson.ObjectID, slug string, req models.UpdateRepoRequest) (*models.Repository, error) {
	repo, err := repository.FindRepoByOwnerAndSlug(ctx, ownerID, slug)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, ErrRepoNotFound
	}
	if repo.OwnerID != ownerID {
		return nil, ErrRepoForbidden
	}

	update := bson.M{"updatedAt": time.Now()}
	if req.Description != nil {
		update["description"] = *req.Description
	}
	if req.Visibility != nil {
		update["visibility"] = *req.Visibility
	}
	if req.Topics != nil {
		update["topics"] = req.Topics
	}
	if req.Settings != nil {
		update["settings"] = req.Settings
	}

	if err := repository.UpdateRepo(ctx, repo.ID, update); err != nil {
		return nil, err
	}
	database.RedisDel(ctx, fmt.Sprintf("repo:%s:%s", ownerID.Hex(), slug))
	database.RedisDelPattern(ctx, fmt.Sprintf("repos:%s:*", ownerID.Hex()))
	return repository.FindRepoByOwnerAndSlug(ctx, ownerID, slug)
}

func DeleteRepository(ctx context.Context, ownerID bson.ObjectID, slug string) error {
	repo, err := ResolveRepo(ctx, ownerID, slug)
	if err != nil {
		return err
	}
	if repo.OwnerID != ownerID {
		return ErrRepoForbidden
	}
	// If this repo is a fork, decrement the upstream's fork count.
	if repo.IsFork && repo.ForkedFromID != nil {
		_ = repository.IncrementRepoStat(ctx, *repo.ForkedFromID, "forks", -1)
	}
	database.RedisDel(ctx, fmt.Sprintf("repo:%s:%s", ownerID.Hex(), slug))
	database.RedisDelPattern(ctx, fmt.Sprintf("repos:%s:*", ownerID.Hex()))

	ownerName := ""
	if u, err := repository.FindUserByIDRaw(ctx, ownerID.Hex()); err == nil && u != nil {
		ownerName = u.Username
	}
	kafka.Publish(ctx, kafka.TopicRepoEvents, kafka.RepoEvent{
		Type: "repo.deleted", RepoID: repo.ID.Hex(),
		RepoSlug: repo.Slug, FullName: repo.FullName,
		OwnerID: ownerID.Hex(), ActorID: ownerID.Hex(),
		ActorName: ownerName, Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "repo.deleted", ActorID: ownerID.Hex(), ActorName: ownerName,
		RepoID: repo.ID.Hex(), RepoName: repo.FullName, Timestamp: time.Now(),
	})
	return repository.DeleteRepo(ctx, repo.ID)
}

// PinRepository sets isPinned = pinned on the repository owned by ownerID
func PinRepository(ctx context.Context, ownerID bson.ObjectID, slug string, pinned bool) (*models.Repository, error) {
	repo, err := repository.FindRepoByOwnerAndSlug(ctx, ownerID, slug)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, ErrRepoNotFound
	}
	if repo.OwnerID != ownerID {
		return nil, ErrRepoForbidden
	}
	if err := repository.UpdateRepo(ctx, repo.ID, bson.M{"isPinned": pinned, "updatedAt": time.Now()}); err != nil {
		return nil, err
	}
	// Bust both the per-repo detail cache and the owner list cache so the
	// updated isPinned value is immediately visible after a page refresh.
	database.RedisDel(ctx, fmt.Sprintf("repo:%s:%s", ownerID.Hex(), slug))
	database.RedisDelPattern(ctx, fmt.Sprintf("repos:%s:*", ownerID.Hex()))
	return repository.FindRepoByOwnerAndSlug(ctx, ownerID, slug)
}

// GetStarStatus returns whether the callerID has starred the repo identified by slug.
func GetStarStatus(ctx context.Context, callerID bson.ObjectID, slug string) (bool, int, error) {
	repo, err := ResolveRepo(ctx, callerID, slug)
	if err != nil {
		return false, 0, ErrRepoNotFound
	}
	for _, id := range repo.StarredBy {
		if id == callerID {
			return true, repo.Stats.Stars, nil
		}
	}
	return false, repo.Stats.Stars, nil
}

// StarRepository adds or removes callerID from the repo's starredBy list
// (idempotent per-user - double-star is rejected with ErrAlreadyStarred).
func StarRepository(ctx context.Context, callerID bson.ObjectID, slug string, star bool) (*models.Repository, error) {
	repo, err := ResolveRepo(ctx, callerID, slug)
	if err != nil {
		return nil, ErrRepoNotFound
	}

	// Check current starred state for this user
	alreadyStarred := false
	for _, id := range repo.StarredBy {
		if id == callerID {
			alreadyStarred = true
			break
		}
	}

	if star && alreadyStarred {
		return nil, ErrAlreadyStarred
	}
	if !star && !alreadyStarred {
		return nil, ErrNotStarred
	}

	var update bson.M
	if star {
		update = bson.M{
			"$addToSet": bson.M{"starredBy": callerID},
			"$inc":      bson.M{"stats.stars": 1},
			"$set":      bson.M{"updatedAt": time.Now()},
		}
	} else {
		update = bson.M{
			"$pull": bson.M{"starredBy": callerID},
			"$inc":  bson.M{"stats.stars": -1},
			"$set":  bson.M{"updatedAt": time.Now()},
		}
	}

	if err := repository.UpdateRepoRaw(ctx, repo.ID, update); err != nil {
		return nil, err
	}
	return repository.FindRepoBySlug(ctx, slug)
}

// HasMergeAccess returns true if callerID is the owner OR a write/admin collaborator
func HasMergeAccess(callerID bson.ObjectID, repo *models.Repository) bool {
	if repo.OwnerID == callerID {
		return true
	}
	for _, c := range repo.Collaborators {
		if c.UserID == callerID && (c.Role == "write" || c.Role == "admin") {
			return true
		}
	}
	return false
}

// ForkRepository creates a copy of the upstream repo owned by callerID, then
// copies all files from upstream's default branch into the new fork.
func ForkRepository(ctx context.Context, callerID bson.ObjectID, callerUsername, upstreamSlug string, req models.ForkRepoRequest) (*models.Repository, error) {
	upstream, err := ResolveRepo(ctx, callerID, upstreamSlug)
	if err != nil {
		return nil, err
	}

	// Choose fork name
	forkName := req.Name
	if forkName == "" {
		forkName = upstream.Name
	}
	forkSlug := slugify(forkName)

	existing, err := repository.FindRepoByOwnerAndSlug(ctx, callerID, forkSlug)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.IsFork && existing.ForkedFromID != nil && *existing.ForkedFromID == upstream.ID {
			return nil, ErrAlreadyForked
		}
		forkSlug = forkSlug + "-fork"
		forkName = forkName + "-fork"
	}

	now := time.Now()
	fork := &models.Repository{
		Name:          forkName,
		Slug:          forkSlug,
		FullName:      fmt.Sprintf("%s/%s", callerUsername, forkSlug),
		Description:   upstream.Description,
		OwnerID:       callerID,
		OwnerType:     "user",
		Visibility:    upstream.Visibility,
		IsFork:        true,
		ForkedFromID:  &upstream.ID,
		DefaultBranch: upstream.DefaultBranch,
		Branches:      upstream.Branches,
		Tags:          []string{},
		Topics:        upstream.Topics,
		Language:      upstream.Language,
		Collaborators: []models.Collaborator{},
		Settings:      upstream.Settings,
		Stats:         models.RepoStats{},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := repository.CreateRepo(ctx, fork); err != nil {
		return nil, err
	}

	kafka.Publish(ctx, kafka.TopicRepoEvents, kafka.RepoEvent{
		Type: "repo.forked", RepoID: fork.ID.Hex(),
		RepoSlug: fork.Slug, FullName: fork.FullName,
		OwnerID: callerID.Hex(), ActorID: callerID.Hex(),
		ActorName: callerUsername, Timestamp: time.Now(),
	})
	_ = repository.InsertActivity(ctx, &models.ActivityEvent{
		Type: "repo.forked", ActorID: callerID.Hex(), ActorName: callerUsername,
		RepoID: fork.ID.Hex(), RepoName: fork.FullName, Timestamp: time.Now(),
	})

	// Increment upstream fork count
	_ = repository.IncrementRepoStat(ctx, upstream.ID, "forks", 1)

	// Copy all files from upstream default branch into fork
	files, err := repository.FindAllFilesByBranch(ctx, upstream.ID, upstream.DefaultBranch)
	if err != nil {
		return nil, err
	}
	for i := range files {
		files[i].ID = bson.NewObjectID()
		files[i].RepoID = fork.ID
		files[i].UpdatedAt = now
		_ = repository.UpsertFile(ctx, &files[i])
	}

	return fork, nil
}

// ListForks returns all repositories that were forked from the given upstream slug
func ListForks(ctx context.Context, callerID bson.ObjectID, upstreamSlug string) ([]models.Repository, error) {
	upstream, err := ResolveRepo(ctx, callerID, upstreamSlug)
	if err != nil {
		return nil, err
	}
	return repository.FindReposByForkedFrom(ctx, upstream.ID)
}
