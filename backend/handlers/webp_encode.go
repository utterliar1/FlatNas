//go:build !arm

package handlers

import (
	"bytes"
	"fmt"
	"image"

	"github.com/deepteams/webp"
)

func normalizeRasterToWebP(content []byte, contentType string, ext string) ([]byte, string, string, bool, error) {
	switch ext {
	case ".png", ".jpg", ".jpeg":
		// Only normalize static raster formats; keep gif/svg/ico untouched.
	default:
		return content, contentType, ext, false, nil
	}

	// 解码前查尺寸防解压炸弹：5MB 的 PNG 可声明数亿像素画布
	cfg, _, err := image.DecodeConfig(bytes.NewReader(content))
	if err != nil {
		return content, contentType, ext, false, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 ||
		int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return content, contentType, ext, false, fmt.Errorf("icon dimensions too large: %dx%d", cfg.Width, cfg.Height)
	}

	img, _, err := image.Decode(bytes.NewReader(content))
	if err != nil {
		return content, contentType, ext, false, err
	}

	if webPQuality < 1 {
		webPQuality = 1
	}
	if webPQuality > 100 {
		webPQuality = 100
	}

	var out bytes.Buffer
	if err := webp.Encode(&out, img, &webp.Options{
		Quality: float32(webPQuality),
	}); err != nil {
		return content, contentType, ext, false, err
	}

	normalized := out.Bytes()
	if len(normalized) == 0 {
		return content, contentType, ext, false, fmt.Errorf("empty webp output")
	}
	return normalized, "image/webp", ".webp", true, nil
}
