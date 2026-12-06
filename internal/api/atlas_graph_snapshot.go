package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/revyl/cli/internal/filelock"
)

// AtlasGraphSnapshotDirEnv names a directory that the CLI processes of one
// caller, such as an Atlas Chat run, share: the first read of a graph scope
// is kept there, and later and concurrent reads of the same scope reuse it, so
// the caller pays for one graph request and answers from one snapshot.
const AtlasGraphSnapshotDirEnv = "REVYL_ATLAS_GRAPH_SNAPSHOT_DIR"

func (c *Client) getAtlasGraphSnapshot(ctx context.Context, dir, path string, query AtlasQuery) (AtlasResponse, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(c.baseURL + path + "?" + query.values().Encode() + "\n" + strings.Join(query.LaunchTerms, "\n")))
	name := filepath.Join(dir, hex.EncodeToString(key[:]))
	release, err := filelock.Acquire(ctx, name+".lock")
	if err != nil {
		return nil, err
	}
	defer release()
	// #nosec G304 -- the name is a digest inside the caller's snapshot directory.
	stored, err := os.ReadFile(name + ".json")
	if err == nil {
		var snapshot AtlasResponse
		if json.Unmarshal(stored, &snapshot) == nil {
			return snapshot, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	graph, err := c.getAtlas(ctx, path, query)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(graph)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(name+".json", encoded, 0o600); err != nil {
		return nil, err
	}
	return graph, nil
}
