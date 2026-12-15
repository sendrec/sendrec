package video

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/httputil"
)

// SubscriptionCanceler cancels a paid subscription. The billing package's
// Creem client satisfies it; it is nil when billing is not configured.
type SubscriptionCanceler interface {
	CancelSubscription(ctx context.Context, subscriptionID string) error
}

func (h *Handler) SetSubscriptionCanceler(c SubscriptionCanceler) {
	h.subscriptionCanceler = c
}

// DeleteAccount permanently deletes the signed-in user, their videos and
// stored files, and any workspace they own alone. It is ordered so that
// nothing is removed until it is safe to remove everything:
//
//  1. Refuse while they own a workspace other people use: deleting it would
//     take those people's work with it.
//  2. Cancel their subscriptions, personal and their own workspaces'. A paying
//     customer must not be charged after leaving, so a failure stops here.
//  3. Delete their stored objects. The rows that name them go in step 4, and
//     nothing could find the objects afterwards.
//  4. Delete the rows, ending with the user. Analytics tables and a few other
//     references do not cascade, so those rows go first.
//
// Each step can be repeated, so a request that fails part-way can be retried.
func (h *Handler) DeleteAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := auth.UserIDFromContext(ctx)

	shared, err := h.queryStrings(ctx,
		`SELECT o.name FROM organizations o
		 JOIN organization_members m ON m.organization_id = o.id AND m.user_id = $1 AND m.role = 'owner'
		 WHERE EXISTS (SELECT 1 FROM organization_members x WHERE x.organization_id = o.id AND x.user_id <> $1)
		 ORDER BY o.name`, userID)
	if err != nil {
		slog.Error("delete-account: failed to check workspaces", "user_id", userID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to delete account")
		return
	}
	if len(shared) > 0 {
		httputil.WriteError(w, http.StatusConflict, fmt.Sprintf(
			"You own workspaces other people use: %s. Transfer ownership or remove the other members before deleting your account.",
			strings.Join(shared, ", ")))
		return
	}

	ownOrgs, err := h.queryStrings(ctx,
		`SELECT organization_id::text FROM organization_members WHERE user_id = $1 AND role = 'owner'`, userID)
	if err != nil {
		slog.Error("delete-account: failed to list own workspaces", "user_id", userID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to delete account")
		return
	}

	if !h.cancelSubscriptions(w, r, &userID, ownOrgs) {
		return
	}
	if err := h.purge(ctx, &userID, ownOrgs); err != nil {
		slog.Error("delete-account: failed to delete", "user_id", userID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to delete account; please try again")
		return
	}

	slog.Info("delete-account: account deleted", "user_id", userID, "workspaces", len(ownOrgs))
	w.WriteHeader(http.StatusNoContent)
}

// DeleteWorkspace permanently deletes a workspace with every member's videos
// in it, in the same order as DeleteAccount and for the same reasons. The
// members keep their accounts and personal videos.
func (h *Handler) DeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := auth.UserIDFromContext(ctx)
	orgID := chi.URLParam(r, "orgId")

	var role string
	err := h.db.QueryRow(ctx,
		`SELECT role FROM organization_members WHERE organization_id = $1 AND user_id = $2`,
		orgID, userID,
	).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusNotFound, "organization not found")
		return
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to verify membership")
		return
	}
	if role != "owner" {
		httputil.WriteError(w, http.StatusForbidden, "only owners can delete the organization")
		return
	}

	orgs := []string{orgID}
	if !h.cancelSubscriptions(w, r, nil, orgs) {
		return
	}
	if err := h.purge(ctx, nil, orgs); err != nil {
		slog.Error("delete-workspace: failed to delete", "org_id", orgID, "user_id", userID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to delete organization; please try again")
		return
	}

	slog.Info("delete-workspace: workspace deleted", "org_id", orgID, "user_id", userID)
	w.WriteHeader(http.StatusNoContent)
}

// cancelSubscriptions cancels the subscriptions of the user, if any, and the
// workspaces. It writes the error response and returns false when one cannot
// be canceled.
func (h *Handler) cancelSubscriptions(w http.ResponseWriter, r *http.Request, userID *string, orgIDs []string) bool {
	ctx := r.Context()
	subscriptions, err := h.queryStrings(ctx,
		`SELECT creem_subscription_id FROM users WHERE id = $1 AND creem_subscription_id IS NOT NULL
		 UNION ALL
		 SELECT creem_subscription_id FROM organizations WHERE id = ANY($2::uuid[]) AND creem_subscription_id IS NOT NULL`,
		userID, orgIDs)
	if err != nil {
		slog.Error("delete: failed to list subscriptions", "org_ids", orgIDs, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to check subscriptions; nothing was deleted")
		return false
	}
	if len(subscriptions) > 0 && h.subscriptionCanceler == nil {
		slog.Error("delete: subscription to cancel but billing is not configured", "subscription_ids", subscriptions)
		httputil.WriteError(w, http.StatusInternalServerError, "your subscription could not be canceled; nothing was deleted")
		return false
	}
	for _, id := range subscriptions {
		if err := h.subscriptionCanceler.CancelSubscription(ctx, id); err != nil {
			slog.Error("delete: failed to cancel subscription", "subscription_id", id, "error", err)
			httputil.WriteError(w, http.StatusBadGateway, "your subscription could not be canceled; nothing was deleted. Please try again")
			return false
		}
	}

	return true
}

// purge deletes everything the workspaces hold and, unless userID is nil,
// everything the user owns and the user. It finishes even if the client leaves.
func (h *Handler) purge(ctx context.Context, userID *string, orgIDs []string) error {
	purgeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()

	// One statement fences the account's videos and collects what they store.
	// Marking them deleted makes every job's "publish only while live" guard
	// refuse them from here on, and a job that published first has its key
	// read here, because the update waits for its row lock and sees its
	// result. Every key then goes to the retired-objects sweep, which deletes
	// it again once nothing references it: that retries a failed delete and
	// catches an upload through a URL issued before the deletion. Without
	// that record nothing would find these objects once the rows are gone,
	// so nothing is deleted if this fails. #325, #326.
	keys, err := h.queryStrings(purgeCtx,
		`WITH fenced AS (
		     UPDATE videos SET status = 'deleted', updated_at = now()
		     WHERE user_id = $1 OR organization_id = ANY($2::uuid[])
		     RETURNING file_key, thumbnail_key, transcript_key, webcam_key, branding_logo_key
		 ),
		 collected AS (
		     SELECT k FROM fenced
		     CROSS JOIN LATERAL unnest(ARRAY[file_key, thumbnail_key, transcript_key, webcam_key, branding_logo_key]) AS k
		     WHERE k IS NOT NULL
		     UNION
		     SELECT logo_key FROM user_branding
		     WHERE ((user_id = $1 AND organization_id IS NULL) OR organization_id = ANY($2::uuid[])) AND logo_key IS NOT NULL
		 ),
		 scheduled AS (
		     INSERT INTO retired_objects (key, delete_after)
		     SELECT k, now() + INTERVAL '`+uploadURLGrace+`' FROM collected
		     ON CONFLICT (key) DO UPDATE SET delete_after = GREATEST(retired_objects.delete_after, EXCLUDED.delete_after)
		 )
		 SELECT k FROM collected`,
		userID, orgIDs)
	if err != nil {
		return fmt.Errorf("fence videos and schedule the final purge: %w", err)
	}

	// Logos are shared: a workspace's branding and every video in it name the
	// same object, so a key someone staying still uses is left to the sweep,
	// which keeps it. Media keys belong to one video each. IS NOT TRUE, not
	// NOT: organization_id is NULL on personal videos.
	deletable, err := h.queryStrings(purgeCtx,
		`SELECT k FROM unnest($1::text[]) AS k
		 WHERE NOT EXISTS (
		     SELECT 1 FROM videos v
		     WHERE (v.user_id = $2 OR v.organization_id = ANY($3::uuid[])) IS NOT TRUE AND v.status != 'deleted'
		       AND k IN (v.file_key, v.thumbnail_key, v.transcript_key, v.webcam_key, v.branding_logo_key))
		   AND NOT EXISTS (
		     SELECT 1 FROM user_branding b
		     WHERE b.logo_key = k
		       AND ((b.user_id = $2 AND b.organization_id IS NULL) OR b.organization_id = ANY($3::uuid[])) IS NOT TRUE)`,
		keys, userID, orgIDs)
	if err != nil {
		return fmt.Errorf("check shared files: %w", err)
	}
	// Everything else is deleted as the user asked even when an object will not
	// go; the record above retries it.
	for _, key := range deletable {
		if err := deleteWithRetry(purgeCtx, h.storage, key, 3); err != nil {
			slog.Error("delete: failed to delete object, leaving it to the sweep", "key", key, "error", err)
		}
	}

	videos := `SELECT id FROM videos WHERE user_id = $1 OR organization_id = ANY($2::uuid[])`
	both := []any{userID, orgIDs}
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM video_views WHERE video_id IN (` + videos + `)`, both},
		{`DELETE FROM view_milestones WHERE video_id IN (` + videos + `)`, both},
		{`DELETE FROM segment_engagement WHERE video_id IN (` + videos + `)`, both},
		{`DELETE FROM cta_clicks WHERE video_id IN (` + videos + `)`, both},
		{`DELETE FROM videos WHERE user_id = $1 OR organization_id = ANY($2::uuid[])`, both},
		{`DELETE FROM notification_preferences WHERE user_id = $1`, []any{userID}},
		{`DELETE FROM organization_invites WHERE invited_by = $1`, []any{userID}},
		{`DELETE FROM organizations WHERE id = ANY($1::uuid[])`, []any{orgIDs}},
		{`DELETE FROM users WHERE id = $1`, []any{userID}},
	} {
		if _, err := h.db.Exec(purgeCtx, step.sql, step.args...); err != nil {
			return fmt.Errorf("%s: %w", step.sql, err)
		}
	}

	return nil
}

func (h *Handler) queryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := h.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
