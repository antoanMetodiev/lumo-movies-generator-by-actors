// Package generator mirrors MoviesGeneratorByActorsService — a write-only
// pipeline that pulls a movie's full data from TMDB and populates the
// shared "movies" catalog table (the same one lumo-movies-svc owns).
package generator

import (
	"context"
	"errors"
	"lumo-movies-generator-by-actors/internal/enrich"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"lumo-movies-generator-by-actors/internal/models"
)

// ErrBlocked: InsertMovie of a movie taken down on a copyright request.
var ErrBlocked = errors.New("title was removed on a copyright request and can't be added again")

// BlockedTitlesSchema is lumo-movies-svc's blocklist.Schema — created here
// too, so this service never queries a table that isn't there yet.
const BlockedTitlesSchema = `CREATE TABLE IF NOT EXISTS blocked_titles (
	tmdb_id    text PRIMARY KEY,
	title      text NOT NULL DEFAULT '',
	reason     text NOT NULL DEFAULT '',
	blocked_at timestamptz NOT NULL DEFAULT now()
)`

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// FindByVideoURL mirrors MovieRepository.findByVideoURL — the dedup check
// saveMovie uses. Only the id is actually needed by any caller here.
func (r *Repository) FindByVideoURL(ctx context.Context, videoURL string) (*uuid.UUID, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx, "SELECT id FROM movies WHERE video_url = $1", videoURL).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &id, nil
}

// decodeStringList / encodeStringList mirror StringListConverter — "{}" or
// NULL <-> empty list, otherwise a "{a,b,c}" string split/joined on commas
// (no escaping, matching the Java converter's own limitation exactly).
// Only encode is actually needed here (this service never reads a movie
// back out), kept for parity with the other lumo-* Go rewrites.
func encodeStringList(list []string) string {
	if len(list) == 0 {
		return "{}"
	}
	return "{" + strings.Join(list, ",") + "}"
}

// InsertMovie mirrors MoviesGeneratorByActorsService.saveMovie: one movie
// row (including this service's own video_urls column, always empty —
// never populated anywhere in the original either), its images, and the
// movies_actors links to already-managed actor ids. Runs in a transaction
// since it's several statements that must land together. vidm_player,
// fmoon_player, abs_player, vidme_player, and players_checked are left at
// their column defaults (NULL/false) — this service's own Movie entity
// never had those fields to begin with. tmdb_id is populated (see the
// models.Movie doc comment for why that one's no longer left NULL too).
func (r *Repository) InsertMovie(ctx context.Context, m *models.Movie, castActorIDs []uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if m.ID == uuid.Nil {
		m.ID = uuid.New()
	}

	// Taken down on a copyright request (lumo-movies-svc internal/movies/
	// takedown.go, the site admin's "Remove (DMCA)"): never add it again.
	if m.TmdbID != nil && *m.TmdbID != "" {
		var blocked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM blocked_titles WHERE tmdb_id = $1)`, *m.TmdbID).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return ErrBlocked
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO movies (id, version, title, poster_img_url, special_text, trailer_url,
			search_tag, genres, description, release_date, tmdb_rating, background_img_url, created_at,
			video_url, tmdb_id, trailer_urls, video_urls)
		VALUES ($1,0,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		m.ID, m.Title, m.PosterImgURL, m.SpecialText, m.TrailerURL,
		m.SearchTag, m.Genres, m.Description, m.ReleaseDate, m.TmdbRating, m.BackgroundImgURL, m.CreatedAt,
		m.VideoURL, m.TmdbID, encodeStringList(m.TrailerURLs), encodeStringList(m.VideoURLs),
	)
	if err != nil {
		return err
	}

	for _, img := range m.ImagesList {
		if img.ID == uuid.Nil {
			img.ID = uuid.New()
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO movies_images (id, version, image_type, image_url, movie_id) VALUES ($1,0,$2,$3,$4)`,
			img.ID, img.ImageType, img.ImageURL, m.ID)
		if err != nil {
			return err
		}
	}

	for _, actorID := range castActorIDs {
		_, err = tx.Exec(ctx,
			`INSERT INTO movies_actors (movie_id, actor_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`,
			m.ID, actorID)
		if err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// Translations, artwork and facts for the new title — in the background
	// (internal/enrich); the sync in tools/translations-backfill catches misses.
	if m.TmdbID != nil {
		enrich.Title(r.pool, "movie", *m.TmdbID)
	}
	return nil
}
