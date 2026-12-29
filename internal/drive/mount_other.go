//go:build !linux

package drive

import "github.com/rclone/rclone/cmd/mountlib"

func (d *Drive) mounter() mountlib.MountFn { return nil }
