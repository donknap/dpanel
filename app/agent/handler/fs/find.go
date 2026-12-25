package fs

import (
	"context"
	"fmt"
	"os"
	"path"

	"github.com/donknap/dpanel/app/agent/internal"
	agentTypes "github.com/donknap/dpanel/app/agent/types"
)

type FindCommand struct {
	Name  string
	users *UsersCommand
}

const findCommandName = "find"

func NewFindCommand(users *UsersCommand) *FindCommand {
	return &FindCommand{Name: findCommandName, users: users}
}

func (self *FindCommand) Run(ctx context.Context, root *os.Root, option options) (any, error) {
	start, err := normalizePath(option.path)
	if err != nil {
		return nil, err
	}
	reader := internal.NewFileDataReader(root, self.users.read(root))
	result := make([]agentTypes.FileData, 0)
	var walk func(string) error
	walk = func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		match := true
		if option.name != "" {
			match, err = path.Match(option.name, path.Base(name))
			if err != nil {
				return fmt.Errorf("invalid --name pattern: %w", err)
			}
		}
		// 名称只筛选结果，不匹配的目录仍需遍历。起始目录本身不列入结果。
		if match && (name != start || !info.IsDir()) {
			item, err := reader.Read(name, info)
			if err != nil {
				return err
			}
			item.Path = path.Join("/", name)
			result = append(result, item)
		}
		if !info.IsDir() {
			return nil
		}
		entries, err := readDirectory(root, name)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err = walk(path.Join(name, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if err = walk(start); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
