package video

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/httputil"
	"github.com/sendrec/sendrec/internal/organization"
	"github.com/sendrec/sendrec/internal/plans"
	"github.com/sendrec/sendrec/internal/validate"
)

const defaultPageSize = 50
const maxPageSize = 100

type listItem struct {
	ID                    string             `json:"id"`
	Title                 string             `json:"title"`
	Status                string             `json:"status"`
	Duration              int                `json:"duration"`
	ShareToken            string             `json:"shareToken"`
	ShareURL              string             `json:"shareUrl"`
	CreatedAt             string             `json:"createdAt"`
	ShareExpiresAt        *string            `json:"shareExpiresAt"`
	ViewCount             int64              `json:"viewCount"`
	UniqueViewCount       int64              `json:"uniqueViewCount"`
	ThumbnailURL          string             `json:"thumbnailUrl,omitempty"`
	HasPassword           bool               `json:"hasPassword"`
	CommentMode           string             `json:"commentMode"`
	CommentCount          int64              `json:"commentCount"`
	TranscriptStatus      string             `json:"transcriptStatus"`
	TranscriptHidden      bool               `json:"transcriptHidden"`
	ViewNotification      *string            `json:"viewNotification"`
	DownloadEnabled       bool               `json:"downloadEnabled"`
	CtaText               *string            `json:"ctaText"`
	CtaUrl                *string            `json:"ctaUrl"`
	EmailGateEnabled      bool               `json:"emailGateEnabled"`
	SummaryStatus         string             `json:"summaryStatus"`
	DocumentStatus        string             `json:"documentStatus"`
	SuggestedTitle        *string            `json:"suggestedTitle"`
	FolderID              *string            `json:"folderId"`
	TranscriptionLanguage *string            `json:"transcriptionLanguage"`
	NoiseReduction        bool               `json:"noiseReduction"`
	Pinned                bool               `json:"pinned"`
	CaptureWarning        *string            `json:"captureWarning"`
	Tags                  []listItemTag      `json:"tags"`
	Playlists             []listItemPlaylist `json:"playlists"`
}

type listItemTag struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Color *string `json:"color"`
}

type listItemPlaylist struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type watchResponse struct {
	Title            string              `json:"title"`
	VideoURL         string              `json:"videoUrl"`
	Duration         int                 `json:"duration"`
	Creator          string              `json:"creator"`
	CreatedAt        string              `json:"createdAt"`
	ContentType      string              `json:"contentType"`
	ThumbnailURL     string              `json:"thumbnailUrl,omitempty"`
	TranscriptStatus string              `json:"transcriptStatus"`
	TranscriptURL    string              `json:"transcriptUrl,omitempty"`
	Segments         []TranscriptSegment `json:"segments,omitempty"`
	Branding         brandingConfig      `json:"branding"`
	CtaText          *string             `json:"ctaText,omitempty"`
	CtaUrl           *string             `json:"ctaUrl,omitempty"`
	Summary          string              `json:"summary,omitempty"`
	Chapters         []Chapter           `json:"chapters,omitempty"`
	SummaryStatus    string              `json:"summaryStatus"`
	Document         string              `json:"document,omitempty"`
	DocumentStatus   string              `json:"documentStatus"`
}

func generateShareToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

type limitsResponse struct {
	MaxVideosPerMonth       int            `json:"maxVideosPerMonth"`
	MaxVideoDurationSeconds int            `json:"maxVideoDurationSeconds"`
	VideosUsedThisMonth     int            `json:"videosUsedThisMonth"`
	BrandingEnabled         bool           `json:"brandingEnabled"`
	AiEnabled               bool           `json:"aiEnabled"`
	TranscriptionEnabled    bool           `json:"transcriptionEnabled"`
	NoiseReductionEnabled   bool           `json:"noiseReductionEnabled"`
	MaxPlaylists            int            `json:"maxPlaylists"`
	PlaylistsUsed           int            `json:"playlistsUsed"`
	MaxOrgsOwned            int            `json:"maxOrgsOwned"`
	OrgsUsed                int            `json:"orgsUsed"`
	RetentionDays           int            `json:"retentionDays"`
	FieldLimits             map[string]int `json:"fieldLimits"`
}

func (h *Handler) Limits(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())

	orgID := auth.OrgIDFromContext(r.Context())
	var plan string
	if orgID != "" {
		plan, _ = h.getOrgPlan(r.Context(), orgID)
	} else {
		plan, _ = h.getUserPlan(r.Context(), userID)
	}

	maxVideos := h.maxVideosPerMonth
	maxDuration := h.maxVideoDurationSeconds
	if plans.IsPaid(plan) {
		maxVideos = 0
		maxDuration = 0
	}

	var videosUsed int
	if maxVideos > 0 {
		var err error
		if orgID != "" {
			videosUsed, err = h.countOrgVideosThisMonth(r.Context(), orgID)
		} else {
			videosUsed, err = h.countVideosThisMonth(r.Context(), userID)
		}
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to check video limit")
			return
		}
	}

	maxPlaylists := h.maxPlaylists
	var playlistsUsed int
	if plans.IsPaid(plan) {
		maxPlaylists = 0
	} else {
		_ = h.db.QueryRow(r.Context(),
			`SELECT COUNT(*) FROM playlists WHERE user_id = $1`,
			userID,
		).Scan(&playlistsUsed)
	}

	var userPlan string
	if orgID != "" {
		userPlan, _ = h.getUserPlan(r.Context(), userID)
	} else {
		userPlan = plan
	}

	maxOrgsOwned := h.maxOrgsOwned
	var orgsUsed int
	if plans.IsPaid(userPlan) {
		maxOrgsOwned = 0
	} else if maxOrgsOwned > 0 {
		_ = h.db.QueryRow(r.Context(),
			`SELECT COUNT(*) FROM organization_members WHERE user_id = $1 AND role = 'owner'`,
			userID,
		).Scan(&orgsUsed)
	}

	var retentionDays int
	if orgID != "" {
		_ = h.db.QueryRow(r.Context(),
			"SELECT retention_days FROM organizations WHERE id = $1", orgID,
		).Scan(&retentionDays)
	} else {
		_ = h.db.QueryRow(r.Context(),
			"SELECT retention_days FROM users WHERE id = $1", userID,
		).Scan(&retentionDays)
	}

	httputil.WriteJSON(w, http.StatusOK, limitsResponse{
		MaxVideosPerMonth:       maxVideos,
		MaxVideoDurationSeconds: maxDuration,
		VideosUsedThisMonth:     videosUsed,
		BrandingEnabled:         h.brandingEnabled,
		AiEnabled:               h.aiEnabled,
		TranscriptionEnabled:    h.transcriptionEnabled,
		NoiseReductionEnabled:   h.noiseReductionFilter != "",
		MaxPlaylists:            maxPlaylists,
		PlaylistsUsed:           playlistsUsed,
		MaxOrgsOwned:            maxOrgsOwned,
		OrgsUsed:                orgsUsed,
		RetentionDays:           retentionDays,
		FieldLimits:             validate.FieldLimits(),
	})
}

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	limit := defaultPageSize
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 {
		limit = l
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}

	offset := 0
	if o, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && o > 0 {
		offset = o
	}

	query := strings.TrimSpace(r.URL.Query().Get("q"))

	baseQuery, args := scopedVideosQuery(r.Context())
	paramIdx := 2

	if query != "" {
		escaped := strings.NewReplacer(``, ``, `%`, `\%`, `_`, `\_`).Replace(query)
		args = append(args, "%"+escaped+"%")
		baseQuery += fmt.Sprintf(` AND (v.title ILIKE $%d OR EXISTS (
			SELECT 1 FROM jsonb_array_elements(v.transcript_json) seg
			WHERE seg->>'text' ILIKE $%d OR seg->>'speaker' ILIKE $%d
		))`, paramIdx, paramIdx, paramIdx)
		paramIdx++
	}

	folderFilter := r.URL.Query().Get("folder_id")
	if folderFilter == "unfiled" {
		baseQuery += " AND f.id IS NULL"
	} else if folderFilter != "" {
		baseQuery += fmt.Sprintf(` AND f.id = $%d`, paramIdx)
		args = append(args, folderFilter)
		paramIdx++
	}

	tagFilter := r.URL.Query().Get("tag_id")
	if tagFilter != "" {
		baseQuery += fmt.Sprintf(` AND EXISTS (
			SELECT 1 FROM video_tags vt JOIN tags t ON t.id = vt.tag_id
			WHERE vt.video_id = v.id AND vt.tag_id = $%d
			  AND t.organization_id IS NOT DISTINCT FROM v.organization_id
		)`, paramIdx)
		args = append(args, tagFilter)
		paramIdx++
	}

	baseQuery += fmt.Sprintf(` ORDER BY v.created_at DESC, v.id LIMIT $%d OFFSET $%d`, paramIdx, paramIdx+1)
	args = append(args, limit, offset)

	rows, err := h.db.Query(r.Context(), baseQuery, args...)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list videos")
		return
	}
	defer rows.Close()

	items := []listItem{}
	for rows.Next() {
		item, err := h.scanListItem(r.Context(), rows)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to scan video")
			return
		}
		items = append(items, item)
	}

	httputil.WriteJSON(w, http.StatusOK, items)
}

func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	query, args := scopedVideosQuery(r.Context())
	item, err := h.scanListItem(r.Context(), h.db.QueryRow(r.Context(), query+` AND v.id = $2`, append(args, chi.URLParam(r, "id"))...))
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, item)
}

// scopedVideosQuery selects what scanListItem reads, for the videos of the
// current workspace or of the user's personal library. Further conditions
// start at $2.
func scopedVideosQuery(ctx context.Context) (string, []any) {
	query := `SELECT v.id, v.title, v.status, v.duration, v.share_token, v.created_at, v.share_expires_at,
		    (SELECT COUNT(*) FROM video_views vv WHERE vv.video_id = v.id) AS view_count,
		    (SELECT COUNT(DISTINCT vv.viewer_hash) FROM video_views vv WHERE vv.video_id = v.id) AS unique_view_count,
		    v.thumbnail_key, v.share_password, v.comment_mode,
		    (SELECT COUNT(*) FROM video_comments vc WHERE vc.video_id = v.id) AS comment_count,
		    v.transcript_status, v.view_notification, v.download_enabled, v.cta_text, v.cta_url, v.email_gate_enabled, v.summary_status, v.document_status,
		    v.suggested_title, f.id AS folder_id, v.transcription_language, v.noise_reduction, v.pinned, NULLIF(concat_ws(' ', v.capture_warning, v.processing_error), ''),
		    COALESCE((SELECT json_agg(json_build_object('id', t.id, 'name', t.name, 'color', t.color) ORDER BY t.name)
		      FROM video_tags vt JOIN tags t ON t.id = vt.tag_id
		      WHERE vt.video_id = v.id
		        AND t.organization_id IS NOT DISTINCT FROM v.organization_id), '[]'::json) AS tags_json,
		    COALESCE((SELECT json_agg(json_build_object('id', p.id, 'title', p.title) ORDER BY p.title)
		      FROM playlist_videos pv JOIN playlists p ON p.id = pv.playlist_id
		      WHERE pv.video_id = v.id), '[]'::json) AS playlists_json,
		    v.transcript_hidden
		 FROM videos v
		 LEFT JOIN folders f ON f.id = v.folder_id
		   AND f.organization_id IS NOT DISTINCT FROM v.organization_id
		   AND (v.organization_id IS NOT NULL OR f.user_id = v.user_id)
		 WHERE v.status != 'deleted'`

	if orgID := auth.OrgIDFromContext(ctx); orgID != "" {
		return query + ` AND v.organization_id = $1`, []any{orgID}
	}
	return query + ` AND v.user_id = $1 AND v.organization_id IS NULL`, []any{auth.UserIDFromContext(ctx)}
}

func (h *Handler) scanListItem(ctx context.Context, row pgx.Row) (listItem, error) {
	var item listItem
	var createdAt time.Time
	var shareExpiresAt *time.Time
	var thumbnailKey *string
	var sharePassword *string
	var tagsJSON string
	var playlistsJSON string
	if err := row.Scan(&item.ID, &item.Title, &item.Status, &item.Duration, &item.ShareToken, &createdAt, &shareExpiresAt, &item.ViewCount, &item.UniqueViewCount, &thumbnailKey, &sharePassword, &item.CommentMode, &item.CommentCount, &item.TranscriptStatus, &item.ViewNotification, &item.DownloadEnabled, &item.CtaText, &item.CtaUrl, &item.EmailGateEnabled, &item.SummaryStatus, &item.DocumentStatus, &item.SuggestedTitle, &item.FolderID, &item.TranscriptionLanguage, &item.NoiseReduction, &item.Pinned, &item.CaptureWarning, &tagsJSON, &playlistsJSON, &item.TranscriptHidden); err != nil {
		return listItem{}, err
	}
	if err := json.Unmarshal([]byte(tagsJSON), &item.Tags); err != nil {
		item.Tags = make([]listItemTag, 0)
	}
	if item.Tags == nil {
		item.Tags = make([]listItemTag, 0)
	}
	if err := json.Unmarshal([]byte(playlistsJSON), &item.Playlists); err != nil {
		item.Playlists = make([]listItemPlaylist, 0)
	}
	if item.Playlists == nil {
		item.Playlists = make([]listItemPlaylist, 0)
	}
	item.CreatedAt = createdAt.Format(time.RFC3339)
	if shareExpiresAt != nil {
		formatted := shareExpiresAt.Format(time.RFC3339)
		item.ShareExpiresAt = &formatted
	}
	item.ShareURL = h.baseURL + "/watch/" + item.ShareToken
	item.HasPassword = sharePassword != nil
	if thumbnailKey != nil {
		thumbURL, err := h.storage.GenerateDownloadURL(ctx, *thumbnailKey, 1*time.Hour)
		if err == nil {
			item.ThumbnailURL = thumbURL
		}
	}
	return item, nil
}

func (h *Handler) Watch(w http.ResponseWriter, r *http.Request) {
	shareToken := chi.URLParam(r, "shareToken")

	var videoID string
	var title string
	var duration int
	var fileKey string
	var creator string
	var createdAt time.Time
	var shareExpiresAt *time.Time
	var thumbnailKey *string
	var sharePassword *string
	var transcriptKey *string
	var transcriptJSON *string
	var transcriptStatus string
	var ownerID string
	var ownerEmail string
	var viewNotification *string
	var contentType string
	var ctaText, ctaUrl *string
	var summaryText *string
	var chaptersJSON *string
	var summaryStatus string
	var documentText *string
	var documentStatus string
	var emailGateEnabled bool
	var ubCompanyName, ubLogoKey, ubColorBg, ubColorSurface, ubColorText, ubColorAccent, ubFooterText, ubCustomCSS *string
	var obCompanyName, obLogoKey, obColorBg, obColorSurface, obColorText, obColorAccent, obFooterText, obCustomCSS *string
	var vbCompanyName, vbLogoKey, vbColorBg, vbColorSurface, vbColorText, vbColorAccent, vbFooterText *string
	var videoOrgID *string

	err := h.db.QueryRow(r.Context(),
		`SELECT v.id, v.title, v.duration, v.file_key, u.name, v.created_at, v.share_expires_at, v.thumbnail_key, v.share_password,
		        CASE WHEN NOT v.transcript_hidden THEN v.transcript_key END, CASE WHEN NOT v.transcript_hidden THEN v.transcript_json END, CASE WHEN v.transcript_hidden THEN 'none' ELSE v.transcript_status END,
		        v.user_id, u.email, v.view_notification, v.content_type,
		        ub.company_name, ub.logo_key, ub.color_background, ub.color_surface, ub.color_text, ub.color_accent, ub.footer_text, ub.custom_css,
		        ob.company_name, ob.logo_key, ob.color_background, ob.color_surface, ob.color_text, ob.color_accent, ob.footer_text, ob.custom_css,
		        v.branding_company_name, v.branding_logo_key, v.branding_color_background, v.branding_color_surface, v.branding_color_text, v.branding_color_accent, v.branding_footer_text,
		        v.cta_text, v.cta_url,
		        CASE WHEN NOT v.transcript_hidden THEN v.summary END, CASE WHEN NOT v.transcript_hidden THEN v.chapters END, CASE WHEN v.transcript_hidden THEN 'none' ELSE v.summary_status END,
		        CASE WHEN NOT v.transcript_hidden THEN v.document END, CASE WHEN v.transcript_hidden THEN 'none' ELSE v.document_status END,
		        v.organization_id, v.email_gate_enabled
		 FROM videos v
		 JOIN users u ON u.id = v.user_id
		 LEFT JOIN user_branding ub ON ub.user_id = v.user_id AND ub.organization_id IS NULL
		 LEFT JOIN user_branding ob ON ob.organization_id = v.organization_id
		 WHERE v.share_token = $1 AND v.status IN ('ready', 'processing')`,
		shareToken,
	).Scan(&videoID, &title, &duration, &fileKey, &creator, &createdAt, &shareExpiresAt, &thumbnailKey, &sharePassword,
		&transcriptKey, &transcriptJSON, &transcriptStatus,
		&ownerID, &ownerEmail, &viewNotification, &contentType,
		&ubCompanyName, &ubLogoKey, &ubColorBg, &ubColorSurface, &ubColorText, &ubColorAccent, &ubFooterText, &ubCustomCSS,
		&obCompanyName, &obLogoKey, &obColorBg, &obColorSurface, &obColorText, &obColorAccent, &obFooterText, &obCustomCSS,
		&vbCompanyName, &vbLogoKey, &vbColorBg, &vbColorSurface, &vbColorText, &vbColorAccent, &vbFooterText,
		&ctaText, &ctaUrl,
		&summaryText, &chaptersJSON, &summaryStatus,
		&documentText, &documentStatus,
		&videoOrgID, &emailGateEnabled)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	if shareExpiresAt != nil && time.Now().After(*shareExpiresAt) {
		httputil.WriteError(w, http.StatusGone, "link expired")
		return
	}

	if !h.enforceWatchAccess(w, r, shareToken, sharePassword, emailGateEnabled) {
		return
	}

	baseBranding := brandingSettingsResponse{
		CompanyName: ubCompanyName, LogoKey: ubLogoKey,
		ColorBackground: ubColorBg, ColorSurface: ubColorSurface,
		ColorText: ubColorText, ColorAccent: ubColorAccent, FooterText: ubFooterText,
		CustomCSS: ubCustomCSS,
	}
	if videoOrgID != nil {
		baseBranding = brandingSettingsResponse{
			CompanyName: obCompanyName, LogoKey: obLogoKey,
			ColorBackground: obColorBg, ColorSurface: obColorSurface,
			ColorText: obColorText, ColorAccent: obColorAccent, FooterText: obFooterText,
			CustomCSS: obCustomCSS,
		}
	}
	branding := resolveBranding(r.Context(), h.storage,
		baseBranding,
		brandingSettingsResponse{
			CompanyName: vbCompanyName, LogoKey: vbLogoKey,
			ColorBackground: vbColorBg, ColorSurface: vbColorSurface,
			ColorText: vbColorText, ColorAccent: vbColorAccent, FooterText: vbFooterText,
		},
	)

	viewerUserID := h.viewerUserIDFromRequest(r)

	if r.URL.Query().Get("poll") != "transcript" {
		h.recordViewAsync(r, viewParams{
			videoID:          videoID,
			ownerID:          ownerID,
			ownerEmail:       ownerEmail,
			ownerName:        creator,
			title:            title,
			shareToken:       shareToken,
			viewerUserID:     viewerUserID,
			viewNotification: viewNotification,
		})
	}

	videoURL, err := h.storage.GenerateDownloadURL(r.Context(), fileKey, 1*time.Hour)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to generate video URL")
		return
	}

	var thumbnailURL string
	if thumbnailKey != nil {
		if u, err := h.storage.GenerateDownloadURL(r.Context(), *thumbnailKey, 1*time.Hour); err == nil {
			thumbnailURL = u
		}
	}

	var transcriptURL string
	segments := make([]TranscriptSegment, 0)
	if transcriptKey != nil {
		if u, err := h.storage.GenerateDownloadURL(r.Context(), *transcriptKey, 1*time.Hour); err == nil {
			transcriptURL = u
		}
	}
	if transcriptJSON != nil {
		_ = json.Unmarshal([]byte(*transcriptJSON), &segments)
	}

	var summary string
	chapters := make([]Chapter, 0)
	if summaryText != nil {
		summary = *summaryText
	}
	if chaptersJSON != nil {
		_ = json.Unmarshal([]byte(*chaptersJSON), &chapters)
	}

	var document string
	if documentText != nil {
		document = *documentText
	}

	httputil.WriteJSON(w, http.StatusOK, watchResponse{
		Title:            title,
		VideoURL:         videoURL,
		Duration:         duration,
		Creator:          creator,
		CreatedAt:        createdAt.Format(time.RFC3339),
		ContentType:      contentType,
		ThumbnailURL:     thumbnailURL,
		TranscriptStatus: transcriptStatus,
		TranscriptURL:    transcriptURL,
		Segments:         segments,
		Branding:         branding,
		CtaText:          ctaText,
		CtaUrl:           ctaUrl,
		Summary:          summary,
		Chapters:         chapters,
		SummaryStatus:    summaryStatus,
		Document:         document,
		DocumentStatus:   documentStatus,
	})
}

func (h *Handler) getUserPlan(ctx context.Context, userID string) (string, error) {
	var plan string
	err := h.db.QueryRow(ctx, `SELECT subscription_plan FROM users WHERE id = $1`, userID).Scan(&plan)
	if err != nil {
		return "free", err
	}
	return plan, nil
}

func (h *Handler) countVideosThisMonth(ctx context.Context, userID string) (int, error) {
	var count int
	err := h.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM videos WHERE user_id = $1 AND created_at >= date_trunc('month', now()) AND status != 'deleted'`,
		userID,
	).Scan(&count)
	return count, err
}

func (h *Handler) getOrgPlan(ctx context.Context, orgID string) (string, error) {
	var plan string
	err := h.db.QueryRow(ctx,
		"SELECT subscription_plan FROM organizations WHERE id = $1", orgID,
	).Scan(&plan)
	if err != nil {
		return "free", err
	}
	return plan, nil
}

func orgScope(ctx context.Context) *string {
	orgID := auth.OrgIDFromContext(ctx)
	if orgID == "" {
		return nil
	}
	return &orgID
}

// orgRowFilter builds a WHERE clause and args for access queries against a table
// of user- or workspace-owned rows — videos and playlists both use it. Owner and
// admin can act on any row the workspace owns (filter by organization_id only),
// members only on their own (user_id + organization_id), and personal context
// filters by user_id + organization_id IS NULL.
//
// The clause names bare columns, so callers apply it to unaliased tables.
//
// baseArgs are the leading positional parameters (e.g. SET values in an UPDATE).
// The returned clause uses $N placeholders starting after len(baseArgs).
// An optional suffix (e.g. "AND status != 'deleted'") is appended when non-empty.
func orgRowFilter(ctx context.Context, videoID string, baseArgs []any, suffix string) (string, []any) {
	userID := auth.UserIDFromContext(ctx)
	orgID := auth.OrgIDFromContext(ctx)
	sfx := ""
	if suffix != "" {
		sfx = " " + suffix
	}
	if orgID != "" {
		role := auth.OrgRoleFromContext(ctx)
		if organization.IsAdminOrOwner(role) {
			n := len(baseArgs)
			return fmt.Sprintf("id = $%d AND organization_id = $%d%s", n+1, n+2, sfx),
				append(baseArgs, videoID, orgID)
		}
		n := len(baseArgs)
		return fmt.Sprintf("id = $%d AND user_id = $%d AND organization_id = $%d%s", n+1, n+2, n+3, sfx),
			append(baseArgs, videoID, userID, orgID)
	}
	n := len(baseArgs)
	return fmt.Sprintf("id = $%d AND user_id = $%d AND organization_id IS NULL%s", n+1, n+2, sfx),
		append(baseArgs, videoID, userID)
}

func (h *Handler) countOrgVideosThisMonth(ctx context.Context, orgID string) (int, error) {
	var count int
	err := h.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM videos WHERE organization_id = $1 AND status != 'deleted' AND created_at >= date_trunc('month', now())`,
		orgID,
	).Scan(&count)
	return count, err
}

func computeSummary(daily []dailyViews, todayStr string) analyticsSummary {
	var summary analyticsSummary
	for _, d := range daily {
		summary.TotalViews += d.Views
		summary.UniqueViews += d.UniqueViews
		if d.Date == todayStr {
			summary.ViewsToday = d.Views
		}
		if d.Views > summary.PeakDayViews {
			summary.PeakDayViews = d.Views
			summary.PeakDay = d.Date
		}
	}
	if len(daily) > 0 && summary.TotalViews > 0 {
		avg := float64(summary.TotalViews) / float64(len(daily))
		summary.AverageDailyViews = math.Round(avg*10) / 10
	}
	return summary
}

func sortDailyViews(daily []dailyViews) {
	sort.Slice(daily, func(i, j int) bool {
		return daily[i].Date < daily[j].Date
	})
}

func (h *Handler) Download(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status = 'ready'")
	var title string
	var fileKey string
	var contentType string
	err := h.db.QueryRow(r.Context(),
		`SELECT title, file_key, content_type FROM videos WHERE `+where, args...,
	).Scan(&title, &fileKey, &contentType)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	filename := title + extensionForContentType(contentType)
	downloadURL, err := h.storage.GenerateDownloadURLWithDisposition(r.Context(), fileKey, filename, 1*time.Hour)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to generate download URL")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"downloadUrl": downloadURL})
}

func (h *Handler) GetTranscript(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
	var status string
	var segmentsJSON *string
	err := h.db.QueryRow(r.Context(),
		`SELECT transcript_status, transcript_json FROM videos WHERE `+where, args...,
	).Scan(&status, &segmentsJSON)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	segments := make([]TranscriptSegment, 0)
	if segmentsJSON != nil {
		_ = json.Unmarshal([]byte(*segmentsJSON), &segments)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"status":   status,
		"segments": segments,
	})
}

func (h *Handler) GetDocument(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
	var document string
	err := h.db.QueryRow(r.Context(),
		`SELECT COALESCE(document, '') FROM videos WHERE `+where, args...,
	).Scan(&document)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"document": document})
}

func (h *Handler) WatchDownload(w http.ResponseWriter, r *http.Request) {
	shareToken := chi.URLParam(r, "shareToken")

	var title string
	var fileKey string
	var shareExpiresAt *time.Time
	var sharePassword *string
	var contentType string
	var downloadEnabled bool
	var emailGateEnabled bool

	err := h.db.QueryRow(r.Context(),
		`SELECT title, file_key, share_expires_at, share_password, content_type, download_enabled, email_gate_enabled FROM videos WHERE share_token = $1 AND status IN ('ready', 'processing')`,
		shareToken,
	).Scan(&title, &fileKey, &shareExpiresAt, &sharePassword, &contentType, &downloadEnabled, &emailGateEnabled)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	if !downloadEnabled {
		httputil.WriteError(w, http.StatusForbidden, "downloads are disabled for this video")
		return
	}

	if shareExpiresAt != nil && time.Now().After(*shareExpiresAt) {
		httputil.WriteError(w, http.StatusGone, "link expired")
		return
	}

	if !h.enforceWatchAccess(w, r, shareToken, sharePassword, emailGateEnabled) {
		return
	}

	filename := title + extensionForContentType(contentType)
	downloadURL, err := h.storage.GenerateDownloadURLWithDisposition(r.Context(), fileKey, filename, 1*time.Hour)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to generate download URL")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"downloadUrl": downloadURL})
}
