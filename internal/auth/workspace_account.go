package auth

import (
	"context"

	"github.com/sendrec/sendrec/internal/database"
)

// SCIMProvider names the external_identities rows that hold a workspace
// directory's externalId for a user. They only match SCIM records to accounts;
// sign-in looks identities up under the bare workspace ID.
func SCIMProvider(orgID string) string {
	return "scim:" + orgID
}

// IsWorkspaceAccount reports whether the workspace's own sign-in is the only
// way into the account, as it is for people the workspace provisioned. Such an
// account is the workspace's to manage; any other belongs to its user, even
// when they are a member.
func IsWorkspaceAccount(ctx context.Context, db database.DBTX, orgID, userID string) (bool, error) {
	var managed bool
	err := db.QueryRow(ctx,
		`SELECT u.password = ''
		    AND EXISTS (SELECT 1 FROM external_identities ei WHERE ei.user_id = u.id AND ei.provider = $2)
		    AND NOT EXISTS (SELECT 1 FROM external_identities ei
		                    WHERE ei.user_id = u.id AND ei.provider <> $2 AND ei.provider NOT LIKE 'scim:%')
		 FROM users u WHERE u.id = $1`,
		userID, orgID,
	).Scan(&managed)
	return managed, err
}
