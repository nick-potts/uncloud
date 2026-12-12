package fs

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
)

func ExpandHomeDir(path string) string {
	if len(path) == 0 {
		return path
	}
	if path[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return strings.Replace(path, "~", home, 1)
	}
	return path
}

func Chown(path, username, group string) error {
	uid, gid := -1, -1
	if username != "" {
		usr, err := user.Lookup(username)
		if err != nil {
			return fmt.Errorf("lookup user %q: %w", username, err)
		}
		uid, err = strconv.Atoi(usr.Uid)
		if err != nil {
			return fmt.Errorf("parse %q user ID (UID) %q: %w", username, usr.Uid, err)
		}
	}

	if group != "" {
		grp, err := user.LookupGroup(group)
		if err != nil {
			return fmt.Errorf("lookup group %q: %w", group, err)
		}
		gid, err = strconv.Atoi(grp.Gid)
		if err != nil {
			return fmt.Errorf("parse %q group ID (GID) %q: %w", group, grp.Gid, err)
		}
	}

	if err := os.Chown(path, uid, gid); err != nil {
		return fmt.Errorf("chown %q: %w", path, err)
	}
	return nil
}

func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
