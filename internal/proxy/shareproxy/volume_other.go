//go:build !darwin

package shareproxy

import "errors"

func macVolume(string) (Volume, error) {
	return Volume{}, errors.New("disks under /Volumes are a Mac's")
}
