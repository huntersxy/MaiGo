package expressionvector

import (
	"crypto/sha256"
	"io"

	"github.com/bytedance/sonic"
)

func streamExpressionVectorJSON(w io.Writer, payload persistentExpressionVectorFile) error {
	type header persistentExpressionVectorFile
	h := struct {
		header
		Expressions *struct{} `json:"expressions,omitempty"`
		Clusters    *struct{} `json:"clusters,omitempty"`
	}{header: header(payload)}
	// Override the large slices without putting a second copy of the schema in the writer.
	h.header.Expressions = nil
	h.header.Clusters = nil
	head, err := sonic.ConfigStd.Marshal(h)
	if err != nil {
		return err
	}
	if _, err = w.Write(head[:len(head)-1]); err != nil {
		return err
	}
	if _, err = io.WriteString(w, `,"expressions":`); err != nil {
		return err
	}
	if err = streamExpressionJSONSlice(w, payload.Expressions); err != nil {
		return err
	}
	if len(payload.Clusters) > 0 {
		if _, err = io.WriteString(w, `,"clusters":`); err != nil {
			return err
		}
		if err = streamExpressionJSONSlice(w, payload.Clusters); err != nil {
			return err
		}
	}
	_, err = io.WriteString(w, "}")
	return err
}

func streamExpressionJSONSlice[T any](w io.Writer, items []T) error {
	if items == nil {
		_, err := io.WriteString(w, "null")
		return err
	}
	if _, err := io.WriteString(w, "["); err != nil {
		return err
	}
	const batch = 128
	for i := 0; i < len(items); i += batch {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		part, err := sonic.ConfigStd.Marshal(items[i:min(i+batch, len(items))])
		if err != nil {
			return err
		}
		if _, err = w.Write(part[1 : len(part)-1]); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "]")
	return err
}

func expressionVectorJSONDigest(payload persistentExpressionVectorFile) ([32]byte, error) {
	digest := sha256.New()
	if err := streamExpressionVectorJSON(digest, payload); err != nil {
		return [32]byte{}, err
	}
	var sum [32]byte
	copy(sum[:], digest.Sum(nil))
	return sum, nil
}
