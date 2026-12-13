package verification

import (
	"os"
	"velorax/internal/workspace"
)

func openSnapshotRoot(identity workspace.Identity) (*os.Root, error) {
	root, err := os.OpenRoot(identity.Path)
	if err != nil {
		return nil, err
	}
	if err := checkOpenedRoot(root, identity); err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}
