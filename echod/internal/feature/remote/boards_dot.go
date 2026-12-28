//go:build dot

package remote

import "net/http"

func (f *Remote) boardsList(w http.ResponseWriter)           { http.NotFound(w, nil) }
func (f *Remote) boardsOpen(w http.ResponseWriter, _ []byte) { http.NotFound(w, nil) }
func (f *Remote) boardsClose(w http.ResponseWriter)          { http.NotFound(w, nil) }
