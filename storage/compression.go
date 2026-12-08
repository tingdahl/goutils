package storage

import (
	"errors"

	"github.com/klauspost/compress/zstd"
)

// MaxDecompressedSize bounds Zstandard decompression memory allocation (64 MiB).
const MaxDecompressedSize = 64 << 20

var (
	errDecompressedTooLarge = errors.New("storage: zstd decompressed payload exceeds maximum limit")
	zstdEncoder, _          = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	zstdDecoder, _          = zstd.NewReader(
		nil,
		zstd.WithDecoderMaxMemory(MaxDecompressedSize),
		zstd.WithDecoderMaxWindow(MaxDecompressedSize),
	)
)

// CompressZstd compresses the input data using Zstandard with fastest level.
func CompressZstd(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	return zstdEncoder.EncodeAll(data, make([]byte, 0, len(data))), nil
}

// DecompressZstd decompresses the Zstandard-compressed input data up to MaxDecompressedSize.
func DecompressZstd(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	out, err := zstdDecoder.DecodeAll(data, nil)
	if err != nil {
		return nil, err
	}
	if len(out) > MaxDecompressedSize {
		return nil, errDecompressedTooLarge
	}
	return out, nil
}

// CompressBrotli is an alias for CompressZstd for compatibility.
func CompressBrotli(data []byte) ([]byte, error) {
	return CompressZstd(data)
}

// DecompressBrotli is an alias for DecompressZstd for compatibility.
func DecompressBrotli(data []byte) ([]byte, error) {
	return DecompressZstd(data)
}
