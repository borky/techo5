//go:build !dot

package remote

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/HuskerMinion/techo5/echod/internal/feature/boards"
)

func (f *Remote) boardsList(w http.ResponseWriter) {
	res, err := boards.Get().Execute(context.Background(), "dashboardList", nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (f *Remote) boardsOpen(w http.ResponseWriter, body []byte) {
	var params map[string]any
	if len(body) > 0 && json.Unmarshal(body, &params) != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	res, err := boards.Get().Execute(context.Background(), "openNativeDashboard", params)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (f *Remote) boardsClose(w http.ResponseWriter) {
	res, err := boards.Get().Execute(context.Background(), "closeNativeDashboard", nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
