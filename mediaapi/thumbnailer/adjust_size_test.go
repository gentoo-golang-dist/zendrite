// Copyright 2026 The Zendrite Authors
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package thumbnailer

import (
	"image"
	"image/color"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"codefloe.com/pat-s/zendrite/mediaapi/types"
)

// A thumbnail is never larger than its source in either dimension, whatever
// size and aspect ratio is requested, and never empty.
func TestAdjustSizeIsBoundedBySource(t *testing.T) {
	for name, tc := range map[string]struct {
		srcW, srcH, w, h int
		crop             bool
		wantW, wantH     int
	}{
		"crop to a square":            {200, 100, 50, 50, true, 50, 50},
		"crop to a portrait":          {200, 100, 20, 80, true, 20, 80},
		"crop wider than the source":  {100, 100, 4000, 50, true, 100, 1},
		"crop taller than the source": {100, 100, 50, 4000, true, 1, 100},
		"crop of a flat source":       {4096, 1, 64, 64, true, 1, 1},
		"scale":                       {200, 100, 50, 50, false, 50, 25},
		"scale of a flat source":      {4096, 1, 64, 64, false, 64, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dst := types.Path(filepath.Join(t.TempDir(), "thumbnail"))
			src := image.NewRGBA(image.Rect(0, 0, tc.srcW, tc.srcH))
			w, h, err := adjustSize(dst, src, tc.w, tc.h, tc.crop, pngThumbnail, logrus.NewEntry(logrus.StandardLogger()))
			require.NoError(t, err)
			require.Equal(t, [2]int{tc.wantW, tc.wantH}, [2]int{w, h})
		})
	}
}

// Cropping keeps the center of the image.
func TestAdjustSizeCropsAroundTheCentre(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 300, 100))
	for x := range 300 {
		for y := range 100 {
			if x >= 100 && x < 200 {
				src.Set(x, y, color.RGBA{R: 255, A: 255})
			} else {
				src.Set(x, y, color.RGBA{B: 255, A: 255})
			}
		}
	}
	path := filepath.Join(t.TempDir(), "thumbnail")
	_, _, err := adjustSize(types.Path(path), src, 50, 50, true, pngThumbnail, logrus.NewEntry(logrus.StandardLogger()))
	require.NoError(t, err)
	img, err := readFile(path, testMaxPixels)
	require.NoError(t, err)
	require.Equal(t, image.Rect(0, 0, 50, 50), img.Bounds())
	for _, p := range []image.Point{{2, 25}, {25, 25}, {47, 25}} {
		require.Equal(t, color.RGBA{R: 255, A: 255}, color.RGBAModel.Convert(img.At(p.X, p.Y)), "pixel %v", p)
	}
}
