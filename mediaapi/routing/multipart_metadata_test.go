// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package routing

import (
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The metadata part of a media response is held in memory, so its size is
// limited apart from that of the media.
func TestMultipartMetadataIsLimited(t *testing.T) {
	for name, tc := range map[string]struct {
		metadata string
		wantErr  bool
	}{
		"empty object":   {`{}`, false},
		"unknown fields": {`{"org.example.field":"` + strings.Repeat("a", 1000) + `"}`, false},
		"too large":      {`{"org.example.field":"` + strings.Repeat("a", 1<<20) + `"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				mw := multipart.NewWriter(w)
				w.Header().Set("Content-Type", "multipart/mixed; boundary="+mw.Boundary())
				for _, part := range [][2]string{{"application/json", tc.metadata}, {"text/plain", "media"}} {
					pw, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {part[0]}})
					if err != nil {
						return
					}
					// The client may stop reading early.
					if _, err = io.WriteString(pw, part[1]); err != nil {
						return
					}
				}
				_ = mw.Close()
			}))
			t.Cleanup(srv.Close)

			_, part, err := fetchMultipart(t, srv, 1000)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := io.ReadAll(part.reader)
			require.NoError(t, err)
			assert.Equal(t, "media", string(got))
		})
	}
}
