package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/hub"
)

func (h *Handler) writeGeometry(w http.ResponseWriter, r *http.Request, status int, write func(context.Context) (any, error)) {
	ctx := r.Context()
	var receipt *hub.GeometryWriteReceipt
	expected := r.Header.Values("X-Hub-Geometry-Expected-Foreign-Id")
	if values := r.Header.Values("X-Hub-Geometry-Receipt"); len(values) != 0 {
		if len(values) != 1 || values[0] != "true" {
			writeJSONOrError(w, nil, badRequestError("X-Hub-Geometry-Receipt must be true", nil), 0)
			return
		}
		principal, _ := auth.PrincipalFromContext(ctx)
		if !h.deps.AuthRegistry.CanReadGeometryConfigurationRevisions(principal) {
			writeJSONOrError(w, nil, &hub.HTTPError{
				Status: http.StatusForbidden, Type: "authorization_failed",
				Message: "geometry write receipts require a trusted workspace binding and exact readback grant",
			}, 0)
			return
		}
		var source string
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			if len(expected) != 1 || !validGeometrySource(expected[0]) {
				writeJSONOrError(w, nil, badRequestError("a geometry write receipt requires one nonblank expected foreign ID of at most 512 bytes", nil), 0)
				return
			}
			source = expected[0]
		} else if len(expected) != 0 {
			writeJSONOrError(w, nil, badRequestError("an expected foreign ID is only supported for geometry PUT or DELETE", nil), 0)
			return
		}
		ctx, receipt = hub.WithGeometryWriteReceipt(ctx, source)
		w.Header().Set("Cache-Control", "no-store")
	} else if len(expected) != 0 {
		writeJSONOrError(w, nil, badRequestError("an expected foreign ID requires a geometry write receipt", nil), 0)
		return
	}

	item, err := write(ctx)
	if err == nil && receipt != nil {
		if receipt.Revision <= 0 || receipt.Deleted != (r.Method == http.MethodDelete) ||
			(!receipt.Deleted && len(receipt.PayloadSha256) != 64) {
			writeJSONOrError(w, nil, errors.New("committed geometry receipt was not returned"), 0)
			return
		}
		w.Header().Set("X-Hub-Geometry-Revision", strconv.FormatInt(receipt.Revision, 10))
		if receipt.Deleted {
			w.Header().Set("X-Hub-Geometry-Deleted", "true")
		} else {
			w.Header().Set("X-Hub-Geometry-Payload-Sha256", receipt.PayloadSha256)
		}
	}
	if status == http.StatusNoContent {
		writeNoContentOrError(w, err)
		return
	}
	writeJSONOrError(w, item, err, status)
}

func validGeometrySource(source string) bool {
	return source != "" && len(source) <= 512 && strings.TrimSpace(source) == source &&
		utf8.ValidString(source) && strings.IndexFunc(source, unicode.IsControl) < 0
}
