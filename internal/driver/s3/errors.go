package s3

import (
	"errors"
	"fmt"

	"hanzo.ai/cloud/sdk/object"
	hs3 "github.com/hanzos3/go"
)

// wrap renders a client error in sdk/object's terms. The store's own error stays
// in the chain, so a log still says what the store said.
func wrap(err error) error {
	if err == nil {
		return nil
	}
	if resp, ok := errors.AsType[hs3.ErrorResponse](err); ok {
		return wrapCode(resp.Code, resp.StatusCode, err)
	}
	if zerr, ok := errors.AsType[*zapError](err); ok {
		return wrapCode(zerr.Code, int(zerr.Status), err)
	}
	return err
}

func wrapCode(code string, status int, err error) error {
	var sentinel error
	switch code {
	case "NoSuchBucket":
		sentinel = object.ErrNoBucket
	case "NoSuchKey":
		sentinel = object.ErrNoKey
	case "NoSuchUpload":
		sentinel = object.ErrNoUpload
	case "BucketNotEmpty":
		sentinel = object.ErrNotEmpty
	case "PreconditionFailed", "ConditionalRequestConflict":
		sentinel = object.ErrConflict
	default:
		switch {
		case status == 412:
			sentinel = object.ErrConflict
		case status == 408 || status == 429:
			// Not now: the caller retries, and it is not a refusal.
		case status >= 400 && status < 500:
			sentinel = object.ErrRefused
		}
	}
	if sentinel == nil {
		return err
	}
	return fmt.Errorf("%w: %w", sentinel, err)
}
