package internal

import (
	"fmt"
	"os"
	"path"
	"strconv"
	"syscall"
	"unicode/utf8"

	agentTypes "github.com/donknap/dpanel/app/agent/types"
)

type FileDataReader struct {
	root   *os.Root
	users  map[uint32]string
	groups map[uint32]string
}

func NewFileDataReader(root *os.Root, identities agentTypes.IdentityList) *FileDataReader {
	users := make(map[uint32]string, len(identities.User)+1)
	groups := make(map[uint32]string, len(identities.Group)+1)
	for _, user := range identities.User {
		if _, exists := users[user.UID]; !exists {
			users[user.UID] = user.Name
		}
	}
	for _, group := range identities.Group {
		if _, exists := groups[group.GID]; !exists {
			groups[group.GID] = group.Name
		}
	}
	if _, exists := users[0]; !exists {
		users[0] = "root"
	}
	if _, exists := groups[0]; !exists {
		groups[0] = "root"
	}

	return &FileDataReader{root: root, users: users, groups: groups}
}

func (self *FileDataReader) Read(name string, info os.FileInfo) (agentTypes.FileData, error) {
	if !utf8.ValidString(name) {
		return agentTypes.FileData{}, fmt.Errorf("directory contains a non-UTF-8 filename: %q", []byte(name))
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return agentTypes.FileData{}, fmt.Errorf("read owner for %q: owner is unavailable", name)
	}
	item := agentTypes.FileData{
		Name: path.Base(name), Size: info.Size(), Mode: info.Mode(), ModeText: self.modeText(info.Mode()),
		ModTime: info.ModTime(), UID: stat.Uid, GID: stat.Gid,
		User: identityName(self.users, stat.Uid), Group: identityName(self.groups, stat.Gid),
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := self.root.Readlink(name)
		if err != nil {
			return agentTypes.FileData{}, fmt.Errorf("readlink %q: %w", name, err)
		}
		if !utf8.ValidString(target) {
			return agentTypes.FileData{}, fmt.Errorf("symlink %q has a non-UTF-8 target", name)
		}
		item.LinkName = target
	}
	return item, nil
}

func (self *FileDataReader) modeText(mode os.FileMode) string {
	result := []byte("----------")
	switch {
	case mode.IsDir():
		result[0] = 'd'
	case mode&os.ModeSymlink != 0:
		result[0] = 'l'
	case mode&os.ModeNamedPipe != 0:
		result[0] = 'p'
	case mode&os.ModeSocket != 0:
		result[0] = 's'
	case mode&os.ModeDevice != 0 && mode&os.ModeCharDevice != 0:
		result[0] = 'c'
	case mode&os.ModeDevice != 0:
		result[0] = 'b'
	}
	permissions := []struct {
		mode os.FileMode
		char byte
	}{
		{0o400, 'r'}, {0o200, 'w'}, {0o100, 'x'},
		{0o040, 'r'}, {0o020, 'w'}, {0o010, 'x'},
		{0o004, 'r'}, {0o002, 'w'}, {0o001, 'x'},
	}
	for index, permission := range permissions {
		if mode&permission.mode != 0 {
			result[index+1] = permission.char
		}
	}
	if mode&os.ModeSetuid != 0 {
		if result[3] == 'x' {
			result[3] = 's'
		} else {
			result[3] = 'S'
		}
	}
	if mode&os.ModeSetgid != 0 {
		if result[6] == 'x' {
			result[6] = 's'
		} else {
			result[6] = 'S'
		}
	}
	if mode&os.ModeSticky != 0 {
		if result[9] == 'x' {
			result[9] = 't'
		} else {
			result[9] = 'T'
		}
	}
	return string(result)
}

func identityName(identities map[uint32]string, id uint32) string {
	if name, ok := identities[id]; ok {
		return name
	}
	return strconv.FormatUint(uint64(id), 10)
}
