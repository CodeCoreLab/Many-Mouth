package trae

import "github.com/many-mouth/many-mouth/internal/core/model"

func isFallbackError(err *model.APIError) bool {
	return err != nil && err.Code == "native_fallback"
}
