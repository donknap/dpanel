package logic

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/donknap/dpanel/common/function"
	archiveservice "github.com/donknap/dpanel/common/service/archive"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/google/uuid"
)

// DownloadMode 只决定文件如何交付，文件由业务方准备并指定路径。
type DownloadMode string

const defaultDownloadExpireTime = 30 * time.Second

const (
	DownloadModeSave      DownloadMode = "save"              // 仅保存（默认），返回文件路径，不生成下载链接。
	DownloadModeOnly      DownloadMode = "download"          // 生成下载链接，下载后保留原文件。
	DownloadModeAndDelete DownloadMode = "downloadAndDelete" // 链接过期时清理导出副本。
	DownloadModeStream    DownloadMode = "stream"            // 直接响应文件流，由客户端处理，不在面板保留导出副本。
)

var ErrDownloadStreamUnsupported = errors.New("this operation does not support stream downloads")

type DownloadOption struct {
	Mode           DownloadMode          `json:"mode" binding:"omitempty,oneof=save download downloadAndDelete stream"`
	EnableCompress bool                  `json:"enableCompress"`
	Format         archiveservice.Format `json:"format"`
	ExpireTime     time.Duration         `json:"-" form:"-"`
}

func (self *DownloadOption) SetExportExpireTime(filePath string) error {
	if self.Mode != DownloadModeOnly && self.Mode != DownloadModeAndDelete {
		return nil
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	// 预留发起下载的时间，再按导出文件大小和 1 MiB/s 估算传输时间。
	self.ExpireTime = defaultDownloadExpireTime + time.Duration(info.Size()>>20)*time.Second
	return nil
}

type DownloadResult struct {
	SaveUrl     string `json:"saveUrl,omitempty"`
	DownloadUrl string `json:"downloadUrl,omitempty"`
}

type AttachDownloadTask struct {
	Attach
	FilePath string
}

type Attach struct {
	FileName    string
	ContentType string
}

func (self Attach) PreDownload(filePath string, option DownloadOption) (*DownloadResult, error) {
	if filePath == "" {
		return nil, errors.New("filepath cannot be empty")
	}
	result := &DownloadResult{}
	task := &AttachDownloadTask{Attach: self, FilePath: filePath}
	var fileInfo os.FileInfo
	switch option.Mode {
	case "", DownloadModeSave:
		result.SaveUrl = filePath
		return result, nil
	case DownloadModeOnly:
		result.SaveUrl = filePath
	case DownloadModeAndDelete:
		// SafeDelete 会把根目录外的路径重新拼到根目录下，不能让删除目标偏离下载原件。
		absolutePath, err := filepath.Abs(filePath)
		if err != nil {
			return nil, err
		}
		root, err := filepath.Abs(storage.Local{}.GetSaveRootPath())
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, absolutePath)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		fileInfo, err = os.Lstat(absolutePath)
		if err != nil {
			return nil, err
		}
		if !fileInfo.Mode().IsRegular() {
			return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		task.FilePath = absolutePath
	case DownloadModeStream:
		return nil, ErrDownloadStreamUnsupported
	default:
		return nil, errors.New("invalid download mode")
	}
	if option.ExpireTime < 0 {
		return nil, errors.New("download expiration must not be negative")
	}
	if option.ExpireTime == 0 {
		option.ExpireTime = defaultDownloadExpireTime
	}
	token := uuid.NewString()
	storage.Cache.Set(fmt.Sprintf(storage.CacheKeyAttach, token), task, option.ExpireTime)
	if option.Mode == DownloadModeAndDelete {
		time.AfterFunc(option.ExpireTime, func() {
			// 同一路径可能已被替换，只清理预下载时登记的文件。
			info, err := os.Lstat(task.FilePath)
			if err == nil && os.SameFile(fileInfo, info) {
				err = function.SafeDelete(storage.Local{}.GetSaveRootPath(), task.FilePath)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("clean up attach download file failed", "path", task.FilePath, "error", err)
			}
		})
	}

	result.DownloadUrl = fmt.Sprintf("%s?id=%s", function.RouterApiUri("/common/attach/download"), token)
	return result, nil
}
