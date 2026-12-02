// Copyright 2026 NetApp, Inc. All Rights Reserved.

package sgapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	testGroupID = "8c1b7a50-0000-4000-8000-000000000001"
	testUserID  = "8c1b7a50-0000-4000-8000-000000000002"
	testShort   = "ba-4f2c1e88"
)

func groupByNamePath() string { return "/api/v4/org/groups/group/" + testShort }

func userByNamePath() string { return "/api/v4/org/users/user/" + testShort }

func accessKeysPath(suffix string) string {
	path := "/api/v4/org/users/" + testUserID + "/s3-access-keys"
	if suffix != "" {
		path += "/" + suffix
	}
	return path
}

// assertStatus returns an assertErr that requires a grid error carrying the given HTTP status.
func assertStatus(code int) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, _ ...interface{}) bool {
		return assert.Error(t, err, "the grid failure must be returned") &&
			assert.Equal(t, code, StatusOf(err), "the returned error must carry the grid's HTTP status")
	}
}

// assertErrContains returns an assertErr that requires an error containing the product's own fragment.
func assertErrContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, _ ...interface{}) bool {
		return assert.ErrorContains(t, err, fragment, "the error must name the failed step")
	}
}

// decodeRequestBody decodes the JSON request body into out. On failure it fails the test and the request
// and returns false.
func decodeRequestBody(t *testing.T, w http.ResponseWriter, r *http.Request, out any) bool {
	raw, err := io.ReadAll(r.Body)
	if !assert.NoError(t, err, "the request body must be readable") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	if err := json.Unmarshal(raw, out); !assert.NoError(t, err, "the request body must be JSON") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// TestIdentityUniqueNames pins that the unique-name helpers add the group/ and user/ prefixes.
func TestIdentityUniqueNames(t *testing.T) {
	if got := GroupUniqueName("acct"); got != "group/acct" {
		t.Errorf("GroupUniqueName = %q, want group/acct", got)
	}
	if got := UserUniqueName("acct"); got != "user/acct" {
		t.Errorf("UserUniqueName = %q, want user/acct", got)
	}
}

// TestCreateGroup pins that CreateGroup posts the spec and returns the server-assigned ID, and that grid errors
// and empty responses are returned as errors.
func TestCreateGroup(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request, call int)
		wantID    string
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "created",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated,
					map[string]any{"id": testGroupID, "uniqueName": "group/" + testShort}, nil)
			},
			wantID:    testGroupID,
			assertErr: assert.NoError,
		},
		{
			name: "grid error",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusConflict, "groups.name_taken")
			},
			assertErr: assertStatus(http.StatusConflict),
		},
		{
			name: "no data",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, nil, nil)
			},
			assertErr: assertErrContains("no data field"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			var body map[string]any
			g.handle(http.MethodPost, "/api/v4/org/groups", func(w http.ResponseWriter, r *http.Request, call int) {
				if decodeRequestBody(t, w, r, &body) {
					tc.handler(w, r, call)
				}
			})

			group, err := g.client(t).CreateGroup(context.Background(), GroupCreate{
				UniqueName:  GroupUniqueName(testShort),
				DisplayName: "display-" + testShort,
			})
			assert.Equal(t, "group/"+testShort, body["uniqueName"], "the POST must carry the group's unique name")
			assert.Equal(t, "display-"+testShort, body["displayName"], "the POST must carry the display name")
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, group, "a failed create must not return a group")
				return
			}
			assert.Equal(t, tc.wantID, group.ID, "the created group must carry the server-assigned ID")
		})
	}
}

// TestGetGroupByShortName pins that GetGroupByShortName returns the typed group plus the raw map with
// unmodelled fields, and nil values on not-found, empty and mistyped responses.
func TestGetGroupByShortName(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request, call int)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "found",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, map[string]any{
					"id":         testGroupID,
					"accountId":  testAccountID,
					"uniqueName": "group/" + testShort,
					"groupURN":   "urn:sgws:identity::" + testAccountID + ":group/" + testShort,
					"extra":      "kept",
				}, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name: "not found",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusNotFound, "groups.not_found")
			},
			assertErr: assertStatus(http.StatusNotFound),
		},
		{
			name: "no data",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, nil, nil)
			},
			assertErr: assertErrContains("no data field"),
		},
		{
			name: "data does not fit the typed group",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, map[string]any{"id": 42}, nil)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				var typeErr *json.UnmarshalTypeError
				return assert.ErrorAs(t, err, &typeErr, "a numeric id must fail decoding into the typed group")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodGet, groupByNamePath(), tc.handler)

			group, raw, err := g.client(t).GetGroupByShortName(context.Background(), testShort)
			tc.assertErr(t, err)
			if err != nil {
				if group != nil || raw != nil {
					t.Errorf("group = %+v raw = %v, want nil on error", group, raw)
				}
				return
			}
			if group.ID != testGroupID {
				t.Errorf("group ID = %q, want %q", group.ID, testGroupID)
			}
			// Fields the client does not model must survive for a later PUT.
			if raw["extra"] != "kept" {
				t.Errorf("raw = %v, want the unmodelled field retained", raw)
			}
		})
	}
}

// TestSetGroupS3Policy pins that SetGroupS3Policy reads the group, replaces only policies.s3 while keeping every
// other field, and returns the PUT result or the group that was read.
func TestSetGroupS3Policy(t *testing.T) {
	policy := &S3Policy{Statement: []S3Statement{{
		Effect:   "Allow",
		Action:   []string{"s3:*"},
		Resource: []string{"arn:aws:s3:::" + testBucket, "arn:aws:s3:::" + testBucket + "/*"},
	}}}

	tests := []struct {
		name       string
		existing   map[string]any
		getStatus  int
		putHandler func(w http.ResponseWriter, r *http.Request, call int)
		assertErr  assert.ErrorAssertionFunc
		wantName   string
	}{
		{
			name: "replaces only the S3 policy",
			existing: map[string]any{
				"id":         testGroupID,
				"uniqueName": "group/" + testShort,
				"policies":   map[string]any{"management": map[string]any{"rootAccess": false}},
				"extra":      "kept",
			},
			putHandler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, map[string]any{"id": testGroupID, "displayName": "updated"}, nil)
			},
			assertErr: assert.NoError,
			wantName:  "updated",
		},
		{
			name:     "empty PUT response returns the group that was read",
			existing: map[string]any{"id": testGroupID, "displayName": "original"},
			putHandler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.WriteHeader(http.StatusNoContent)
			},
			assertErr: assert.NoError,
			wantName:  "original",
		},
		{
			name:      "read fails",
			getStatus: http.StatusNotFound,
			assertErr: assertStatus(http.StatusNotFound),
		},
		{
			name:      "group reported no id",
			existing:  map[string]any{"uniqueName": "group/" + testShort},
			assertErr: assertErrContains("reported no id"),
		},
		{
			name:     "PUT fails",
			existing: map[string]any{"id": testGroupID},
			putHandler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusUnprocessableEntity, "groups.invalid_policy")
			},
			assertErr: assertStatus(http.StatusUnprocessableEntity),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodGet, groupByNamePath(), func(w http.ResponseWriter, _ *http.Request, _ int) {
				if tc.getStatus != 0 {
					writeError(w, tc.getStatus, "groups.not_found")
					return
				}
				writeEnvelope(w, http.StatusOK, tc.existing, nil)
			})

			var body map[string]any
			if tc.putHandler != nil {
				g.handle(http.MethodPut, "/api/v4/org/groups/"+testGroupID,
					func(w http.ResponseWriter, r *http.Request, call int) {
						if decodeRequestBody(t, w, r, &body) {
							tc.putHandler(w, r, call)
						}
					})
			}

			group, err := g.client(t).SetGroupS3Policy(context.Background(), testShort, policy)
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, group, "a failed policy update must not return a group")
				return
			}
			if group.DisplayName != tc.wantName {
				t.Errorf("display name = %q, want %q", group.DisplayName, tc.wantName)
			}

			policies, ok := body["policies"].(map[string]any)
			if !ok || policies["s3"] == nil {
				t.Errorf("PUT body %v carries no S3 policy", body)
			}
			if mgmt, ok := tc.existing["policies"].(map[string]any); ok && mgmt["management"] != nil {
				if policies["management"] == nil {
					t.Errorf("PUT body %v dropped the existing management policy", body)
				}
			}
			for key, value := range tc.existing {
				if key != "policies" {
					assert.Equal(t, value, body[key], "the PUT must keep every field it read, including %q", key)
				}
			}
		})
	}
}

// TestCreateUser pins that CreateUser posts the spec and returns the created user, and that grid errors and
// empty responses are returned as errors.
func TestCreateUser(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request, call int)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "created",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, map[string]any{
					"id":       testUserID,
					"memberOf": []string{testGroupID},
				}, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name: "grid error",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusConflict, "users.name_taken")
			},
			assertErr: assertStatus(http.StatusConflict),
		},
		{
			name: "no data",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, nil, nil)
			},
			assertErr: assertErrContains("no data field"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			var body map[string]any
			g.handle(http.MethodPost, "/api/v4/org/users", func(w http.ResponseWriter, r *http.Request, call int) {
				if decodeRequestBody(t, w, r, &body) {
					tc.handler(w, r, call)
				}
			})

			user, err := g.client(t).CreateUser(context.Background(), UserCreate{
				UniqueName: UserUniqueName(testShort),
				FullName:   "full-" + testShort,
				MemberOf:   []string{testGroupID},
			})
			assert.Equal(t, "user/"+testShort, body["uniqueName"], "the POST must carry the user's unique name")
			assert.Equal(t, "full-"+testShort, body["fullName"], "the POST must carry the full name")
			assert.Equal(t, []string{testGroupID}, asStrings(body["memberOf"]), "the POST must carry the group")
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, user, "a failed create must not return a user")
				return
			}
			if user.ID != testUserID || len(user.MemberOf) != 1 {
				t.Errorf("user = %+v, want %s in one group", user, testUserID)
			}
		})
	}
}

// TestGetUserByShortName pins that GetUserByShortName returns the typed user plus the raw map with unmodelled
// fields, and nil values on not-found, empty and mistyped responses.
func TestGetUserByShortName(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request, call int)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "found",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, map[string]any{
					"id":         testUserID,
					"uniqueName": "user/" + testShort,
					"memberOf":   []string{testGroupID},
					"extra":      "kept",
				}, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name: "not found",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusNotFound, "users.not_found")
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, IsNotFound(err), "a missing user must be reported as not found")
			},
		},
		{
			name: "no data",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, nil, nil)
			},
			assertErr: assertErrContains("no data field"),
		},
		{
			name: "data does not fit the typed user",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, map[string]any{"id": 42}, nil)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				var typeErr *json.UnmarshalTypeError
				return assert.ErrorAs(t, err, &typeErr, "a numeric id must fail decoding into the typed user")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodGet, userByNamePath(), tc.handler)

			user, raw, err := g.client(t).GetUserByShortName(context.Background(), testShort)
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, user, "a failed lookup must not return a user")
				assert.Nil(t, raw, "a failed lookup must not return a raw map")
				return
			}
			assert.Equal(t, testUserID, user.ID, "the typed user must carry the grid's user ID")
			assert.Equal(t, []string{testGroupID}, user.MemberOf, "the typed user must carry its group memberships")
			// Fields the client does not model must survive for a later PUT.
			assert.Equal(t, "kept", raw["extra"], "the raw map must keep fields the typed user does not model")
		})
	}
}

// TestEnsureUserInGroup pins that EnsureUserInGroup puts the user back with the group appended to its existing
// memberships only when it is missing, and returns read, id and PUT failures.
func TestEnsureUserInGroup(t *testing.T) {
	const otherGroup = "8c1b7a50-0000-4000-8000-0000000000ff"

	tests := []struct {
		name       string
		existing   map[string]any
		getStatus  int
		putHandler func(w http.ResponseWriter, r *http.Request, call int)
		assertErr  assert.ErrorAssertionFunc
		wantPut    bool
		wantGroups []string
	}{
		{
			name:       "already a member",
			existing:   map[string]any{"id": testUserID, "memberOf": []string{otherGroup, testGroupID}},
			assertErr:  assert.NoError,
			wantGroups: []string{otherGroup, testGroupID},
		},
		{
			name:     "added and grid echoes the user",
			existing: map[string]any{"id": testUserID, "memberOf": []string{otherGroup}},
			putHandler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, map[string]any{
					"id":       testUserID,
					"memberOf": []string{otherGroup, testGroupID},
				}, nil)
			},
			assertErr:  assert.NoError,
			wantPut:    true,
			wantGroups: []string{otherGroup, testGroupID},
		},
		{
			name:     "added and grid answers with no body",
			existing: map[string]any{"id": testUserID},
			putHandler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.WriteHeader(http.StatusNoContent)
			},
			assertErr:  assert.NoError,
			wantPut:    true,
			wantGroups: []string{testGroupID},
		},
		{
			name:      "read fails",
			getStatus: http.StatusServiceUnavailable,
			assertErr: assertStatus(http.StatusServiceUnavailable),
		},
		{
			name:      "user reported no id",
			existing:  map[string]any{"uniqueName": "user/" + testShort},
			assertErr: assertErrContains("reported no id"),
		},
		{
			name:     "PUT fails",
			existing: map[string]any{"id": testUserID},
			putHandler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusForbidden, "users.forbidden")
			},
			assertErr: assertStatus(http.StatusForbidden),
			wantPut:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodGet, userByNamePath(), func(w http.ResponseWriter, _ *http.Request, _ int) {
				if tc.getStatus != 0 {
					writeError(w, tc.getStatus, "users.unavailable")
					return
				}
				writeEnvelope(w, http.StatusOK, tc.existing, nil)
			})

			var body map[string]any
			if tc.putHandler != nil {
				g.handle(http.MethodPut, "/api/v4/org/users/"+testUserID,
					func(w http.ResponseWriter, r *http.Request, call int) {
						if decodeRequestBody(t, w, r, &body) {
							tc.putHandler(w, r, call)
						}
					})
			}

			user, err := g.client(t).EnsureUserInGroup(context.Background(), testShort, testGroupID)
			if got := g.callCount(http.MethodPut, "/api/v4/org/users/"+testUserID); (got == 1) != tc.wantPut {
				t.Errorf("user PUT %d times, want PUT = %t", got, tc.wantPut)
			}
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, user, "a failed membership update must not return a user")
				return
			}
			if strings.Join(user.MemberOf, ",") != strings.Join(tc.wantGroups, ",") {
				t.Errorf("memberOf = %v, want %v", user.MemberOf, tc.wantGroups)
			}
			if tc.wantPut {
				assert.Equal(t, tc.wantGroups, asStrings(body["memberOf"]),
					"the PUT must keep the existing memberships and append the group")
			}
		})
	}
}

// TestDeleteIdentitiesTolerateNotFound pins that group, user and access-key deletes treat 404 as success and
// return every other grid failure.
func TestDeleteIdentitiesTolerateNotFound(t *testing.T) {
	deleteKey := func(c *Client) error { return c.DeleteAccessKey(context.Background(), testUserID, "AKIA0001") }

	tests := []struct {
		name      string
		path      string
		status    int
		del       func(c *Client) error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "group deleted",
			path:      "/api/v4/org/groups/" + testGroupID,
			status:    http.StatusNoContent,
			del:       func(c *Client) error { return c.DeleteGroup(context.Background(), testGroupID) },
			assertErr: assert.NoError,
		},
		{
			name:      "group already gone",
			path:      "/api/v4/org/groups/" + testGroupID,
			status:    http.StatusNotFound,
			del:       func(c *Client) error { return c.DeleteGroup(context.Background(), testGroupID) },
			assertErr: assert.NoError,
		},
		{
			name:      "group delete forbidden",
			path:      "/api/v4/org/groups/" + testGroupID,
			status:    http.StatusForbidden,
			del:       func(c *Client) error { return c.DeleteGroup(context.Background(), testGroupID) },
			assertErr: assertStatus(http.StatusForbidden),
		},
		{
			name:      "user deleted",
			path:      "/api/v4/org/users/" + testUserID,
			status:    http.StatusNoContent,
			del:       func(c *Client) error { return c.DeleteUser(context.Background(), testUserID) },
			assertErr: assert.NoError,
		},
		{
			name:      "user already gone",
			path:      "/api/v4/org/users/" + testUserID,
			status:    http.StatusNotFound,
			del:       func(c *Client) error { return c.DeleteUser(context.Background(), testUserID) },
			assertErr: assert.NoError,
		},
		{
			name:      "access key already gone",
			path:      accessKeysPath("AKIA0001"),
			status:    http.StatusNotFound,
			del:       deleteKey,
			assertErr: assert.NoError,
		},
		{
			name:      "access key delete unavailable",
			path:      accessKeysPath("AKIA0001"),
			status:    http.StatusServiceUnavailable,
			del:       deleteKey,
			assertErr: assertStatus(http.StatusServiceUnavailable),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodDelete, tc.path, func(w http.ResponseWriter, _ *http.Request, _ int) {
				if tc.status == http.StatusNoContent {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				writeError(w, tc.status, "identities.delete")
			})

			tc.assertErr(t, tc.del(g.client(t)))
			assert.Equal(t, 1, g.callCount(http.MethodDelete, tc.path), "the delete must reach the grid exactly once")
		})
	}
}

// TestListAccessKeys pins that ListAccessKeys returns every listed key and returns grid errors and empty
// responses as errors.
func TestListAccessKeys(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request, call int)
		want      int
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "two keys",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, []map[string]any{
					{"id": "key-1", "displayName": "****ABCD"},
					{"id": "key-2", "displayName": "****EFGH"},
				}, nil)
			},
			want:      2,
			assertErr: assert.NoError,
		},
		{
			name: "grid error",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusNotFound, "users.not_found")
			},
			assertErr: assertStatus(http.StatusNotFound),
		},
		{
			name: "no data",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusOK, nil, nil)
			},
			assertErr: assertErrContains("no data field"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodGet, accessKeysPath(""), tc.handler)

			keys, err := g.client(t).ListAccessKeys(context.Background(), testUserID)
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, keys, "a failed list must not return keys")
				return
			}
			if len(keys) != tc.want {
				t.Errorf("keys = %+v, want %d", keys, tc.want)
			}
		})
	}
}

// TestCreateAccessKey pins that CreateAccessKey sends a nil expiry as an explicit null and a set expiry as its
// value, returns the minted credentials, and that a response without credentials, an empty response or a grid
// error is an error.
func TestCreateAccessKey(t *testing.T) {
	expiry := "2026-12-31T23:59:59.000Z"

	tests := []struct {
		name      string
		expires   *string
		wantBody  string
		handler   func(w http.ResponseWriter, r *http.Request, call int)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "minted",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, map[string]any{
					"id":              "key-1",
					"accessKey":       "AKIA0001",
					"secretAccessKey": "s3cr3t",
				}, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:     "minted with expiry",
			expires:  &expiry,
			wantBody: `{"expires":"2026-12-31T23:59:59.000Z"}`,
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, map[string]any{
					"id":              "key-1",
					"accessKey":       "AKIA0001",
					"secretAccessKey": "s3cr3t",
					"expires":         expiry,
				}, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name: "response without credentials",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, map[string]any{"id": "key-1"}, nil)
			},
			assertErr: assertErrContains("carried no credentials"),
		},
		{
			name: "no data",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeEnvelope(w, http.StatusCreated, nil, nil)
			},
			assertErr: assertErrContains("no data field"),
		},
		{
			name: "grid error",
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeError(w, http.StatusForbidden, "users.forbidden")
			},
			assertErr: assertStatus(http.StatusForbidden),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)

			var raw []byte
			g.handle(http.MethodPost, accessKeysPath(""), func(w http.ResponseWriter, r *http.Request, call int) {
				var err error
				raw, err = io.ReadAll(r.Body)
				if !assert.NoError(t, err, "the access-key request body must be readable") {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				tc.handler(w, r, call)
			})

			key, err := g.client(t).CreateAccessKey(context.Background(), testUserID, tc.expires)
			// A nil expiry must reach the grid as an explicit null.
			wantBody := `{"expires":null}`
			if tc.wantBody != "" {
				wantBody = tc.wantBody
			}
			assert.JSONEq(t, wantBody, string(raw), "the request body must carry exactly the requested expiry")
			tc.assertErr(t, err)
			if err != nil {
				assert.Nil(t, key, "a failed mint must not return a key")
				return
			}
			if key.AccessKey != "AKIA0001" || key.SecretAccessKey != "s3cr3t" {
				t.Errorf("key = %+v, want the minted credentials", key)
			}
			assert.Equal(t, tc.expires, key.Expires, "the minted key must carry the expiry the grid returned")
		})
	}
}

// TestDeleteAllAccessKeys pins that DeleteAllAccessKeys deletes each listed key by id, falling back to the
// access key, and returns 0 with the error when the list or a delete fails.
func TestDeleteAllAccessKeys(t *testing.T) {
	tests := []struct {
		name        string
		keys        []map[string]any
		listStatus  int
		deleteFails bool
		want        int
		wantDeletes []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name: "deletes by id and falls back to the access key",
			keys: []map[string]any{
				{"id": "key-1"},
				{"accessKey": "AKIA0002"},
			},
			want:        2,
			wantDeletes: []string{"key-1", "AKIA0002"},
			assertErr:   assert.NoError,
		},
		{
			name:      "no keys",
			keys:      []map[string]any{},
			want:      0,
			assertErr: assert.NoError,
		},
		{
			name:       "list fails",
			listStatus: http.StatusNotFound,
			assertErr:  assertStatus(http.StatusNotFound),
		},
		{
			name:        "delete fails",
			keys:        []map[string]any{{"id": "key-1"}},
			deleteFails: true,
			wantDeletes: []string{"key-1"},
			assertErr:   assertStatus(http.StatusInternalServerError),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrid(t)
			g.handle(http.MethodGet, accessKeysPath(""), func(w http.ResponseWriter, _ *http.Request, _ int) {
				if tc.listStatus != 0 {
					writeError(w, tc.listStatus, "users.not_found")
					return
				}
				writeEnvelope(w, http.StatusOK, tc.keys, nil)
			})
			for _, handle := range tc.wantDeletes {
				g.handle(http.MethodDelete, accessKeysPath(handle),
					func(w http.ResponseWriter, _ *http.Request, _ int) {
						if tc.deleteFails {
							writeError(w, http.StatusInternalServerError, "users.delete_key")
							return
						}
						w.WriteHeader(http.StatusNoContent)
					})
			}

			count, err := g.client(t).DeleteAllAccessKeys(context.Background(), testUserID)
			tc.assertErr(t, err)
			if err != nil {
				if count != 0 {
					t.Errorf("count = %d, want 0 on error", count)
				}
				return
			}
			if count != tc.want {
				t.Errorf("count = %d, want %d", count, tc.want)
			}
			for _, handle := range tc.wantDeletes {
				if got := g.callCount(http.MethodDelete, accessKeysPath(handle)); got != 1 {
					t.Errorf("key %s deleted %d times, want 1", handle, got)
				}
			}
		})
	}
}

// TestAsStrings pins that asStrings keeps only the string elements of a list and returns nil for a non-list.
func TestAsStrings(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  []string
	}{
		{name: "not a list", value: "group", want: nil},
		{name: "nil", value: nil, want: nil},
		{name: "mixed list keeps strings", value: []any{"a", 1, "b"}, want: []string{"a", "b"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := asStrings(tc.value)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") || (got == nil) != (tc.want == nil) {
				t.Errorf("asStrings(%v) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

// TestRemarshalAndToGenericRejectUnencodable pins that remarshal and toGeneric return the JSON encoding error
// for a value that cannot be encoded.
func TestRemarshalAndToGenericRejectUnencodable(t *testing.T) {
	var typeErr *json.UnsupportedTypeError
	assert.ErrorAs(t, remarshal(map[string]any{"bad": make(chan int)}, &Group{}), &typeErr,
		"remarshal must return the encoding error for a channel")
	_, err := toGeneric(make(chan int))
	assert.ErrorAs(t, err, &typeErr, "toGeneric must return the encoding error for a channel")
}
