// Copyright 2024 New Vector Ltd.
// Copyright 2017 Vector Creations Ltd
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

package thumbnailer

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	// Imported for gif codec.
	_ "image/gif"
	"image/jpeg"
	// Imported for png codec.
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	animatedwebp "github.com/gen2brain/webp"
	log "github.com/sirupsen/logrus"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"codefloe.com/pat-s/zendrite/mediaapi/storage"
	"codefloe.com/pat-s/zendrite/mediaapi/storage/filestore"
	"codefloe.com/pat-s/zendrite/mediaapi/types"
	"codefloe.com/pat-s/zendrite/setup/config"
)

// GenerateThumbnails generates the configured thumbnail sizes for the source file.
func GenerateThumbnails(
	ctx context.Context,
	mediaHash types.Base64Hash,
	configs []config.ThumbnailSize,
	mediaMetadata *types.MediaMetadata,
	activeThumbnailGeneration *types.ActiveThumbnailGeneration,
	maxThumbnailGenerators int,
	maxImagePixels int64,
	fileStore filestore.FileStore,
	db storage.Database,
	logger *log.Entry,
) (busy bool, errorReturn error) {
	localPath, cleanup, err := fileStore.LocalPath(ctx, mediaHash)
	if err != nil {
		logger.WithError(err).WithField("mediaHash", mediaHash).Error("Failed to get local path for src file")
		return false, err
	}
	defer cleanup()

	img, err := readFile(localPath, maxImagePixels)
	if err != nil {
		logger.WithError(err).WithField("mediaHash", mediaHash).Error("Failed to read src file")
		return false, err
	}
	for _, singleConfig := range configs {
		// Note: createThumbnail does locking based on activeThumbnailGeneration
		busy, err = createThumbnail(
			ctx, mediaHash, img, types.ThumbnailSize(singleConfig), mediaMetadata,
			activeThumbnailGeneration, maxThumbnailGenerators, fileStore, db, logger, false,
		)
		if err != nil {
			logger.WithError(err).WithField("mediaHash", mediaHash).Error("Failed to generate thumbnails")
			return false, err
		}
		if busy {
			return true, nil
		}
	}
	return false, nil
}

// GenerateThumbnail generates the configured thumbnail size for the source file.
func GenerateThumbnail(
	ctx context.Context,
	mediaHash types.Base64Hash,
	config types.ThumbnailSize,
	mediaMetadata *types.MediaMetadata,
	activeThumbnailGeneration *types.ActiveThumbnailGeneration,
	maxThumbnailGenerators int,
	maxImagePixels int64,
	fileStore filestore.FileStore,
	db storage.Database,
	logger *log.Entry,
) (busy bool, errorReturn error) {
	localPath, cleanup, err := fileStore.LocalPath(ctx, mediaHash)
	if err != nil {
		logger.WithError(err).WithField("mediaHash", mediaHash).Error("Failed to get local path for src file")
		return false, err
	}
	defer cleanup()

	img, err := readFile(localPath, maxImagePixels)
	if err != nil {
		logger.WithError(err).WithFields(log.Fields{
			"mediaHash": mediaHash,
		}).Error("Failed to read src file")
		return false, err
	}
	// Note: createThumbnail does locking based on activeThumbnailGeneration
	busy, err = createThumbnail(
		ctx, mediaHash, img, config, mediaMetadata, activeThumbnailGeneration,
		maxThumbnailGenerators, fileStore, db, logger, false,
	)
	if err != nil {
		logger.WithError(err).WithFields(log.Fields{
			"mediaHash": mediaHash,
		}).Error("Failed to generate thumbnails")
		return false, err
	}
	if busy {
		return true, nil
	}
	return false, nil
}

// GenerateStaticThumbnail stores a still rendition of the source file at its
// own size, for thumbnail requests of an animated image that the image would
// otherwise answer itself (MSC2705). It returns the size it was stored under.
func GenerateStaticThumbnail(
	ctx context.Context,
	mediaHash types.Base64Hash,
	mediaMetadata *types.MediaMetadata,
	activeThumbnailGeneration *types.ActiveThumbnailGeneration,
	maxThumbnailGenerators int,
	maxImagePixels int64,
	fileStore filestore.FileStore,
	db storage.Database,
	logger *log.Entry,
) (size types.ThumbnailSize, busy bool, errorReturn error) {
	localPath, cleanup, err := fileStore.LocalPath(ctx, mediaHash)
	if err != nil {
		return size, false, err
	}
	defer cleanup()
	img, err := readFile(localPath, maxImagePixels)
	if err != nil {
		return size, false, err
	}
	size = types.ThumbnailSize{Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), ResizeMethod: types.Scale}
	busy, err = createThumbnail(
		ctx, mediaHash, img, size, mediaMetadata, activeThumbnailGeneration,
		maxThumbnailGenerators, fileStore, db, logger, true,
	)
	return size, busy, err
}

// ErrTooManyPixels is returned for images with more pixels than allowed.
var ErrTooManyPixels = errors.New("image has too many pixels")

// readFile decodes an image of at most maxPixels pixels.
func readFile(src string, maxPixels int64) (image.Image, error) {
	file, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	const (
		riffHeaderSize  = 12
		webpFlagsOffset = 20
		webpProbeSize   = webpFlagsOffset + 1
	)
	reader := bufio.NewReader(file)
	header, _ := reader.Peek(webpProbeSize)
	if len(header) >= riffHeaderSize && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP" {
		// VP8X must be the first chunk for extended WebP. The animation
		// flag is bit 1 of its first payload byte. Decode one composited
		// frame for animations, and retain x/image for still images.
		const animationFlag = 1 << 1
		if len(header) >= webpProbeSize && string(header[12:16]) == "VP8X" && header[webpFlagsOffset]&animationFlag != 0 {
			// The animation decoder can return a blank canvas for truncated
			// containers. Reject them before decoding the first frame.
			info, statErr := file.Stat()
			if statErr != nil {
				return nil, statErr
			}
			if int64(binary.LittleEndian.Uint32(header[4:8]))+8 > info.Size() {
				return nil, io.ErrUnexpectedEOF
			}
			return decodeLimited(file, maxPixels, animatedwebp.DecodeConfig, func(r io.Reader) (image.Image, error) {
				return animatedwebp.Decode(r)
			})
		}
		return decodeLimited(file, maxPixels, webp.DecodeConfig, webp.Decode)
	}
	return decodeLimited(file, maxPixels, func(r io.Reader) (image.Config, error) {
		config, _, configErr := image.DecodeConfig(r)
		return config, configErr
	}, func(r io.Reader) (image.Image, error) {
		img, _, decodeErr := image.Decode(r)
		return img, decodeErr
	})
}

// decodeLimited decodes an image if its header names at most maxPixels
// pixels. Decoders allocate memory for all pixels before they read any, so a
// small file can otherwise take any amount of memory.
func decodeLimited(
	file io.ReadSeeker, maxPixels int64,
	decodeConfig func(io.Reader) (image.Config, error), decode func(io.Reader) (image.Image, error),
) (image.Image, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	config, err := decodeConfig(bufio.NewReader(file))
	if err != nil {
		return nil, err
	}
	// Divide, as the product of the two may overflow.
	if config.Width > 0 && int64(config.Height) > maxPixels/int64(config.Width) {
		return nil, fmt.Errorf("%w: %dx%d, at most %d are allowed", ErrTooManyPixels, config.Width, config.Height, maxPixels)
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return decode(bufio.NewReader(file))
}

func writeFile(img image.Image, dst string, contentType types.ContentType) (err error) {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { err = out.Close() }()

	if contentType == pngThumbnail {
		return png.Encode(out, img)
	}
	return jpeg.Encode(out, img, &jpeg.Options{
		Quality: 85, //nolint:mnd
	})
}

const (
	pngThumbnail  types.ContentType = "image/png"
	jpegThumbnail types.ContentType = "image/jpeg"
)

// thumbnailContentType returns the format of the thumbnails of a file. As in
// Synapse, PNG and GIF files get PNG thumbnails, which keep their
// transparency, and other images get JPEG thumbnails.
func thumbnailContentType(source types.ContentType) types.ContentType {
	mediaType, _, _ := strings.Cut(string(source), ";")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/png", "image/apng", "image/gif":
		return pngThumbnail
	}
	return jpegThumbnail
}

// thumbnailKey returns a unique string key for the active thumbnail generation lock.
func thumbnailKey(mediaHash types.Base64Hash, config types.ThumbnailSize) string {
	return string(mediaHash) + "/" + fmt.Sprintf("%dx%d-%s", config.Width, config.Height, config.ResizeMethod)
}

// createThumbnail checks if the thumbnail exists, and if not, generates it
// Thumbnail generation is only done once for each non-existing thumbnail.
func createThumbnail(
	ctx context.Context,
	mediaHash types.Base64Hash,
	img image.Image,
	config types.ThumbnailSize,
	mediaMetadata *types.MediaMetadata,
	activeThumbnailGeneration *types.ActiveThumbnailGeneration,
	maxThumbnailGenerators int,
	fileStore filestore.FileStore,
	db storage.Database,
	logger *log.Entry,
	fullSize bool,
) (busy bool, errorReturn error) {
	logger = logger.WithFields(log.Fields{
		"Width":        config.Width,
		"Height":       config.Height,
		"ResizeMethod": config.ResizeMethod,
	})

	// Check if request is larger than original
	if !fullSize && config.Width >= img.Bounds().Dx() && config.Height >= img.Bounds().Dy() {
		return false, nil
	}

	key := thumbnailKey(mediaHash, config)

	// Note: getActiveThumbnailGeneration uses mutexes and conditions from activeThumbnailGeneration
	isActive, busy, err := getActiveThumbnailGeneration(key, activeThumbnailGeneration, maxThumbnailGenerators, logger)
	if err != nil {
		return false, err
	}
	if busy {
		return true, nil
	}

	if isActive {
		// Note: This is an active request that MUST broadcastGeneration to wake up waiting goroutines!
		// Note: broadcastGeneration uses mutexes and conditions from activeThumbnailGeneration
		defer func() {
			// Note: errorReturn is the named return variable so we wrap this in a closure to re-evaluate the arguments at defer-time
			// if err := recover(); err != nil {
			// 	broadcastGeneration(key, activeThumbnailGeneration, config, err.(error), logger)
			// 	panic(err)
			// }
			broadcastGeneration(key, activeThumbnailGeneration, config, errorReturn, logger)
		}()
	}

	exists, err := isThumbnailExists(ctx, mediaHash, config, mediaMetadata, db, fileStore, logger)
	if err != nil || exists {
		return false, err
	}

	tmpDir, err := os.MkdirTemp("", "zendrite-thumbnail-")
	if err != nil {
		return false, fmt.Errorf("failed to create thumbnail temp dir: %w", err)
	}
	defer filestore.RemoveDir(types.Path(tmpDir))

	dst := types.Path(filepath.Join(tmpDir, "content"))

	start := time.Now()
	contentType := thumbnailContentType(mediaMetadata.ContentType)
	width, height, err := adjustSize(dst, img, config.Width, config.Height, config.ResizeMethod == types.Crop, contentType, logger)
	if err != nil {
		return false, err
	}
	logger.WithFields(log.Fields{
		"ActualWidth":  width,
		"ActualHeight": height,
		"processTime":  time.Since(start),
	}).Debugf("Generated thumbnail %s", key)

	stat, err := os.Stat(string(dst))
	if err != nil {
		return false, err
	}
	fileSize := types.FileSizeBytes(stat.Size())

	if err := fileStore.StoreThumbnail(ctx, mediaHash, config, types.Path(tmpDir), fileSize); err != nil {
		logger.WithError(err).Error("Failed to store thumbnail in file store")
		return false, err
	}

	thumbnailMetadata := &types.ThumbnailMetadata{
		MediaMetadata: &types.MediaMetadata{
			MediaID:       mediaMetadata.MediaID,
			Origin:        mediaMetadata.Origin,
			ContentType:   contentType,
			FileSizeBytes: fileSize,
		},
		ThumbnailSize: types.ThumbnailSize{
			Width:        config.Width,
			Height:       config.Height,
			ResizeMethod: config.ResizeMethod,
		},
	}

	err = db.StoreThumbnail(ctx, thumbnailMetadata)
	if err != nil {
		logger.WithError(err).WithFields(log.Fields{
			"ActualWidth":  width,
			"ActualHeight": height,
		}).Error("Failed to store thumbnail metadata in database.")
		return false, err
	}

	return false, nil
}

// adjustSize scales an image to fit within the provided width and height
// If the source aspect ratio is different to the target dimensions, one edge will be smaller than requested
// If crop is set to true, the image will be scaled to fill the width and height with any excess being cropped off.
// The result is never larger than the source: a crop larger than it is made smaller, at the requested aspect ratio.
func adjustSize(dst types.Path, img image.Image, w, h int, crop bool, contentType types.ContentType, logger *log.Entry) (int, int, error) {
	region, w, h := thumbnailGeometry(img.Bounds(), w, h, crop)
	out := scaleImage(img, region, w, h)

	if err := writeFile(out, string(dst), contentType); err != nil {
		logger.WithError(err).Error("Failed to encode and write image")
		return -1, -1, err
	}

	return out.Bounds().Max.X, out.Bounds().Max.Y, nil
}

// thumbnailGeometry returns the region of the source that a thumbnail shows,
// and the size of the thumbnail, which is never larger than that region.
func thumbnailGeometry(src image.Rectangle, w, h int, crop bool) (region image.Rectangle, outW, outH int) {
	srcW, srcH := float64(src.Dx()), float64(src.Dy())
	scaleW, scaleH := srcW/float64(w), srcH/float64(h)
	// clamp rounds a length, keeping it within one pixel and the source.
	clamp := func(length float64, limit int) int {
		return max(1, min(int(math.Round(length)), limit))
	}
	if !crop {
		scale := max(1, scaleW, scaleH)
		return src, clamp(srcW/scale, src.Dx()), clamp(srcH/scale, src.Dy())
	}
	// The largest centered region with the requested aspect ratio. Taking it
	// from the source, rather than from a scaled copy, keeps the copy from
	// growing with the difference between the aspect ratios.
	scale := min(scaleW, scaleH)
	regionW, regionH := clamp(float64(w)*scale, src.Dx()), clamp(float64(h)*scale, src.Dy())
	offset := image.Pt((src.Dx()-regionW)/2, (src.Dy()-regionH)/2) //nolint:mnd // Center the region.
	region = image.Rect(0, 0, regionW, regionH).Add(src.Min).Add(offset)
	return region, min(w, regionW), min(h, regionH)
}

// maxKernelPixels bounds the intermediate image of the high quality scaler,
// which takes 32 bytes for each of its pixels.
const maxKernelPixels = 8 << 20

// scaleImage scales a region of an image to the exact dimensions specified.
func scaleImage(img image.Image, region image.Rectangle, w, h int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	switch {
	case region.Dx() == w && region.Dy() == h:
		draw.Draw(dst, dst.Bounds(), img, region.Min, draw.Src)
	case w*region.Dy() > maxKernelPixels:
		// Needs no intermediate image. The result is large, so the
		// difference in quality is small.
		xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, region, xdraw.Over, nil)
	default:
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, region, xdraw.Over, nil)
	}
	return dst
}
