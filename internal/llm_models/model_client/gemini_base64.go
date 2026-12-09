package model_client

import (
	"encoding/base64"
	"runtime"

	"github.com/cloudwego/base64x"
)

// Decode into bounded scratch when the Gemini payload only needs validation.
func validateGeminiMediaBase64(encoded string) error {
	const block = 8192
	if len(encoded) <= block {
		_, err := base64.StdEncoding.DecodeString(encoded)
		return err
	}
	original := encoded
	var dst [block / 4 * 3]byte
	var src [block]byte
	// Only complete, unpadded quanta may precede the final block.
	// Use the standard decoder for unusual input to preserve accepted whitespace and error offsets.
	for len(encoded) > block {
		var n int
		var err error
		if runtime.GOARCH == "amd64" {
			copy(src[:], encoded[:block])
			n, err = base64x.StdEncoding.Decode(dst[:], src[:])
		} else {
			n, err = base64.StdEncoding.Decode(dst[:], []byte(encoded[:block]))
		}
		if err != nil || n != len(dst) {
			return validateGeminiMediaFallback(original)
		}
		encoded = encoded[block:]
	}
	_, err := base64.StdEncoding.Decode(dst[:], []byte(encoded))
	if err != nil {
		return validateGeminiMediaFallback(original)
	}
	return nil
}

func validateGeminiMediaFallback(encoded string) error {
	_, err := base64.StdEncoding.DecodeString(encoded)
	return err
}
