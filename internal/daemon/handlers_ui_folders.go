package daemon

import (
	"context"
	"net/http"
	"os"
	"path/filepath"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
)

func registerUIFoldersHandler(humaAPI huma.API) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "listUIFolders", Method: http.MethodGet, Path: "/api/v1/ui/folders",
		Summary: "List local folders for the browser",
	}, func(ctx context.Context, in *api.UIFoldersRequest) (*api.UIFoldersResponse, error) {
		principal, ok := PrincipalFromContext(ctx)
		if !ok || principal.Kind != PrincipalWebLocal {
			return nil, api.NewError(http.StatusForbidden, "web_local_operation_forbidden", "folder browsing requires a local web session", "", nil)
		}
		path := in.Path
		if path == "" {
			var err error
			path, err = os.UserHomeDir()
			if err != nil {
				return nil, internalAPIError(err)
			}
		}
		if !filepath.IsAbs(path) {
			return nil, api.NewError(http.StatusBadRequest, "validation", "path must be absolute", "", nil)
		}
		path = filepath.Clean(path)
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
		}
		out := &api.UIFoldersResponse{}
		out.Body.Path = path
		if parent := filepath.Dir(path); parent != path {
			out.Body.Parent = parent
		}
		out.Body.Folders = make([]api.UIFolder, 0)
		for _, entry := range entries {
			child := filepath.Join(path, entry.Name())
			if !entry.IsDir() {
				// Zero can mean a regular file or an unknown type.
				if entry.Type() != 0 && entry.Type()&os.ModeSymlink == 0 {
					continue
				}
				info, err := os.Stat(child)
				if err != nil || !info.IsDir() {
					continue
				}
			}
			out.Body.Folders = append(out.Body.Folders, api.UIFolder{Name: entry.Name(), Path: child})
		}
		return out, nil
	})
}
