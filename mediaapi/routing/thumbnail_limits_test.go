// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package routing

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"codefloe.com/pat-s/gomatrixserverlib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/mediaapi/types"
	"codefloe.com/pat-s/zendrite/setup/config"
	"codefloe.com/pat-s/zendrite/test"
)

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))))
	return buf.Bytes()
}

func (e *asyncUploadEnv) thumbnailOfSize(t *testing.T, mediaID types.MediaID, w, h int, method string) image.Config {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf(
		"/_matrix/client/v1/media/thumbnail/localhost/%s?width=%d&height=%d&method=%s", mediaID, w, h, method,
	), nil)
	Download(
		rec, req, "localhost", mediaID, e.cfg, e.db, e.fileStore, nil, nil,
		e.remote, e.thumbnails, e.pendingUploads, true, "", false,
	)
	require.Equal(t, http.StatusOK, rec.Code, "%dx%d: %s", w, h, rec.Body.String())
	size, _, err := image.DecodeConfig(rec.Body)
	require.NoError(t, err)
	return size
}

// A request for a thumbnail larger than any image is served rather than
// failing, and generates nothing larger than the image.
func TestThumbnailRequestSizeIsBounded(t *testing.T) {
	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		e := newAsyncUploadEnv(t, dbType)
		e.cfg.MaxFileSizeBytes = 1 << 20
		e.cfg.MaxThumbnailGenerators = 10
		e.cfg.DynamicThumbnails = true
		mediaID := e.uploadImage(t, encodePNG(t, 64, 32), "image/png")

		for _, size := range [][2]int{{math.MaxInt32 + 1, 16}, {16, math.MaxInt64}, {math.MaxInt64, math.MaxInt64}} {
			for _, method := range []string{types.Crop, types.Scale} {
				got := e.thumbnailOfSize(t, mediaID, size[0], size[1], method)
				assert.LessOrEqual(t, got.Width, 64)
				assert.LessOrEqual(t, got.Height, 32)
			}
		}
	})
}

// Dynamic thumbnails are stored once per requested size, so the number of
// sizes stored for one file is limited. Requests beyond it are answered with
// what is stored, and the configured sizes stay available.
func TestDynamicThumbnailsPerFileAreLimited(t *testing.T) {
	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		e := newAsyncUploadEnv(t, dbType)
		e.cfg.MaxFileSizeBytes = 1 << 20
		e.cfg.MaxThumbnailGenerators = 10
		e.cfg.DynamicThumbnails = true
		mediaID := e.uploadImage(t, encodePNG(t, 200, 200), "image/png")

		stored := func() int {
			thumbnails, err := e.db.GetThumbnails(context.Background(), mediaID, "localhost")
			require.NoError(t, err)
			return len(thumbnails)
		}
		for i := range maxDynamicThumbnails + 10 {
			e.thumbnailOfSize(t, mediaID, 100+i, 100+i, types.Scale)
		}
		assert.Equal(t, maxDynamicThumbnails, stored())

		// A size stored before the limit was reached is still served.
		assert.Equal(t, 100, e.thumbnailOfSize(t, mediaID, 100, 100, types.Scale).Width)

		e.cfg.ThumbnailSizes = []config.ThumbnailSize{{Width: 32, Height: 32, ResizeMethod: types.Crop}}
		assert.Equal(t, 32, e.thumbnailOfSize(t, mediaID, 32, 32, types.Crop).Width)
		assert.Equal(t, maxDynamicThumbnails+1, stored())
	})
}

// An image with too many pixels is not decoded. A still one answers thumbnail
// requests itself, but an animated one must not answer a request for a still
// thumbnail.
func TestThumbnailOfImageWithTooManyPixels(t *testing.T) {
	test.WithAllDatabases(t, func(t *testing.T, dbType test.DBType) {
		e := newAsyncUploadEnv(t, dbType)
		e.cfg.MaxFileSizeBytes = 1 << 20
		e.cfg.MaxThumbnailGenerators = 10
		e.cfg.MaxImagePixels = 8*8 - 1
		still := e.uploadImage(t, encodePNG(t, 8, 8), "image/png")
		animated := e.uploadImage(t, encodeGIF(t, 2), "image/gif")

		for _, dynamic := range []bool{true, false} {
			e.cfg.DynamicThumbnails = dynamic
			e.cfg.ThumbnailSizes = []config.ThumbnailSize{{Width: 4, Height: 4, ResizeMethod: types.Scale}}
			assert.Equal(t, 8, e.thumbnailOfSize(t, still, 4, 4, types.Scale).Width, "dynamic: %v", dynamic)
			rec := e.thumbnail(animated, "")
			requireRecorderErrCode(t, rec, http.StatusRequestEntityTooLarge, spec.ErrorTooLarge)
		}
	})
}
