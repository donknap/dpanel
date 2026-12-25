package fs

import (
	"fmt"
	"os"
	"path"

	"github.com/donknap/dpanel/app/agent/internal"
	agentTypes "github.com/donknap/dpanel/app/agent/types"
)

type LsCommand struct {
	Name  string
	users *UsersCommand
}

const lsCommandName = "ls"

func NewLsCommand(users *UsersCommand) *LsCommand {
	return &LsCommand{Name: lsCommandName, users: users}
}

func (self *LsCommand) Run(root *os.Root, option options) (any, error) {
	directoryPath, err := normalizePath(option.path)
	if err != nil {
		return nil, err
	}
	entries, err := readDirectory(root, directoryPath)
	if err != nil {
		return nil, fmt.Errorf("read directory: %w", err)
	}
	reader := internal.NewFileDataReader(root, self.users.read(root))
	result := make([]agentTypes.FileData, 0, len(entries))
	for _, entry := range entries {
		name := path.Join(directoryPath, entry.Name())
		info, err := root.Lstat(name)
		if err != nil {
			return nil, fmt.Errorf("lstat %q: %w", entry.Name(), err)
		}
		item, err := reader.Read(name, info)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}
