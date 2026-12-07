package enroll

import (
	"encoding/pem"
	"errors"
)

func pemDecode(b []byte) ([]byte, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("no PEM")
	}
	return block.Bytes, nil
}
