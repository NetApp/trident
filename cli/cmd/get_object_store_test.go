// Copyright 2026 NetApp, Inc. All Rights Reserved.

package cmd

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/cli/api"
	"github.com/netapp/trident/frontend/rest"
	"github.com/netapp/trident/utils/errors"
)

const fakeGetObjectStoreResponse = `{"objectStore":{"objectStoreName":"store-a","objectStoreDriver":"fake","uuid":"1234","state":"online"}}`

func TestObjectStoreList(t *testing.T) {
	tests := []struct {
		name       string
		storeNames []string
		setupMocks func()
		wantErr    bool
		wantOutput string
	}{
		{
			name:       "get named object store",
			storeNames: []string{"store-a"},
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
					httpmock.NewStringResponder(http.StatusOK, fakeGetObjectStoreResponse))
			},
			wantOutput: "store-a\n",
		},
		{
			name: "get all object stores skips ones deleted since listing",
			setupMocks: func() {
				responder, err := httpmock.NewJsonResponder(http.StatusOK, rest.ListObjectStoresResponse{
					ObjectStores: []string{"store-a", "store-b"},
				})
				if err != nil {
					panic(err)
				}
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore", responder)
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
					httpmock.NewStringResponder(http.StatusOK, fakeGetObjectStoreResponse))
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-b",
					httpmock.NewStringResponder(http.StatusNotFound, `{"error":"object store store-b not found"}`))
			},
			wantOutput: "store-a\n",
		},
		{
			name:       "named object store not found",
			storeNames: []string{"store-b"},
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-b",
					httpmock.NewStringResponder(http.StatusNotFound, `{"error":"object store store-b not found"}`))
			},
			wantErr: true,
		},
		{
			name: "list error",
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore",
					httpmock.NewStringResponder(http.StatusInternalServerError, `{"error":"server error"}`))
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			httpmock.Activate()
			defer httpmock.DeactivateAndReset()

			origFormat := OutputFormat
			OutputFormat = FormatName
			defer func() { OutputFormat = origFormat }()

			test.setupMocks()

			var err error
			output := captureOutput(t, func() {
				err = objectStoreList(test.storeNames)
			})

			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.wantOutput, output)
			}
		})
	}
}

// TestObjectStoreList_OutputFormats pins that object stores are written as JSON, YAML, or a table with the name,
// driver, UUID and state of each store.
func TestObjectStoreList_OutputFormats(t *testing.T) {
	tests := []struct {
		name   string
		format string
		check  func(t *testing.T, output string)
	}{
		{
			name:   "json",
			format: FormatJSON,
			check: func(t *testing.T, output string) {
				var got api.MultipleObjectStoreResponse
				require.NoError(t, json.Unmarshal([]byte(output), &got), "the output must be JSON")
				require.Len(t, got.Items, 1, "the one object store must be listed")
				assert.Equal(t, "store-a", got.Items[0]["objectStoreName"], "the store name must be written")
				assert.Equal(t, "1234", got.Items[0]["uuid"], "the store UUID must be written")
			},
		},
		{
			name:   "yaml",
			format: FormatYAML,
			check: func(t *testing.T, output string) {
				assert.Contains(t, output, "objectStoreName: store-a", "the store name must be written as YAML")
				assert.Contains(t, output, "uuid: \"1234\"", "the store UUID must be written as YAML")
			},
		},
		{
			name:   "table",
			format: FormatWide,
			check: func(t *testing.T, output string) {
				for _, want := range []string{"STORAGE DRIVER", "store-a", "fake", "1234", "online"} {
					assert.Contains(t, output, want, "the table must show %q", want)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpmock.Activate()
			t.Cleanup(httpmock.DeactivateAndReset)
			origFormat := OutputFormat
			t.Cleanup(func() { OutputFormat = origFormat })
			OutputFormat = tc.format
			httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
				httpmock.NewStringResponder(http.StatusOK, fakeGetObjectStoreResponse))

			var err error
			output := captureOutput(t, func() { err = objectStoreList([]string{"store-a"}) })
			require.NoError(t, err, "a listed object store must be written")
			tc.check(t, output)
		})
	}
}

// TestObjectStoreList_Errors pins that a transport failure, a server error or an unreadable response stops the
// listing with an error, that only a 404 is a NotFound error, and that only a 404 is skipped when listing all.
func TestObjectStoreList_Errors(t *testing.T) {
	tests := []struct {
		name       string
		storeNames []string
		setupMocks func()
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:       "list cannot reach the server",
			setupMocks: func() {},
			assertErr:  assert.Error,
		},
		{
			name: "list response is not JSON",
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore",
					httpmock.NewStringResponder(http.StatusOK, `{"objectStores":`))
			},
			assertErr: assert.Error,
		},
		{
			name:       "get cannot reach the server",
			storeNames: []string{"store-a"},
			setupMocks: func() {},
			assertErr:  assert.Error,
		},
		{
			name:       "get server error is not NotFound",
			storeNames: []string{"store-a"},
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
					httpmock.NewStringResponder(http.StatusInternalServerError, `{"error":"backend offline"}`))
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "could not get object store store-a", msgAndArgs...) &&
					assert.False(t, errors.IsNotFoundError(err), msgAndArgs...)
			},
		},
		{
			name:       "get not found is NotFound",
			storeNames: []string{"store-a"},
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
					httpmock.NewStringResponder(http.StatusNotFound, `{"error":"not found"}`))
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, errors.IsNotFoundError(err), msgAndArgs...)
			},
		},
		{
			name:       "get response is not JSON",
			storeNames: []string{"store-a"},
			setupMocks: func() {
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
					httpmock.NewStringResponder(http.StatusOK, `{"objectStore":`))
			},
			assertErr: assert.Error,
		},
		{
			name: "server error on one store while listing all is not skipped",
			setupMocks: func() {
				responder, err := httpmock.NewJsonResponder(http.StatusOK, rest.ListObjectStoresResponse{
					ObjectStores: []string{"store-a"},
				})
				if err != nil {
					panic(err)
				}
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore", responder)
				httpmock.RegisterResponder(http.MethodGet, BaseURL()+"/objectstore/store-a",
					httpmock.NewStringResponder(http.StatusInternalServerError, `{"error":"backend offline"}`))
			},
			assertErr: errContainsFn("could not get object store store-a"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpmock.Activate()
			t.Cleanup(httpmock.DeactivateAndReset)
			origFormat := OutputFormat
			t.Cleanup(func() { OutputFormat = origFormat })
			OutputFormat = FormatName
			tc.setupMocks()

			var err error
			output := captureOutput(t, func() { err = objectStoreList(tc.storeNames) })
			tc.assertErr(t, err, "the listing must fail the expected way")
			assert.Empty(t, output, "nothing may be written when the listing fails")
		})
	}
}
