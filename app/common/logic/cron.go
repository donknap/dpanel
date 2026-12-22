package logic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/crontab"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/imports"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/exec"
	containerexec "github.com/donknap/dpanel/common/service/exec/container"
	"github.com/donknap/dpanel/common/service/exec/local"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/google/uuid"
)

var (
	lock = sync.RWMutex{}
)

const (
	taskFileName       = "dpanel-task-%d-%s.%s"
	CronJobName        = "cron:%d"
	CronEventJobName   = "cron:%s:%d"
	CronEventJobSearch = "cron:%s:*"
)

type JobContext struct {
	EventType string
	UseTime   float64
	output    string
	err       error
}

func (self JobContext) Output() string {
	return self.output
}

func (self JobContext) Err() error {
	return self.err
}

type Cron struct {
}

func (self Cron) GetJobName(task *entity.Cron) string {
	if task.Setting != nil && task.Setting.TriggerType == accessor.CronTriggerTypeEvent {
		return fmt.Sprintf(CronEventJobName, task.Setting.EventType, task.ID)
	}
	return fmt.Sprintf(CronJobName, task.ID)
}

func (self Cron) AddCronJob(task *entity.Cron) error {
	option := make([]crontab.Option, 0)
	option = append(option, crontab.WithName(self.GetJobName(task)))
	if task.Setting.EnableRunBlock {
		option = append(option, crontab.WithSkipIfStillRunning())
	}
	option = append(option, crontab.WithRunFunc(func(ctx *crontab.RunFuncContext) {
		slog.Info("cron run", "taskID", task.ID)
		runCtx := context.Background()
		if task.Setting.ScriptRunTimeout > 0 {
			var runCancel context.CancelFunc
			runCtx, runCancel = context.WithTimeout(runCtx, time.Second*time.Duration(task.Setting.ScriptRunTimeout))
			defer runCancel()
		}

		var err error
		defer func() {
			if err != nil {
				slog.Info("cron run finish", "error", err)
				ctx.Err = err
			}
		}()

		containerName := task.Setting.ContainerName
		dockerEnv, err := Env{}.GetEnvByName(task.Setting.DockerEnvName)
		if err != nil {
			return
		}

		entryShell := task.Setting.EntryShell
		extension := "sh"
		switch entryShell {
		case "":
			entryShell = "/bin/sh"
		case "cmd":
			extension = "bat"
		case "powershell":
			extension = "ps1"
		}
		fileName := fmt.Sprintf(taskFileName, task.ID, uuid.NewString(), extension)
		tmpFile, err := storage.Local{}.CreateTempFile(fileName)
		if err != nil {
			return
		}
		tmpFilePath := tmpFile.Name()
		defer os.Remove(tmpFilePath)
		script := task.Setting.Script
		if entryShell == "powershell" || entryShell == "cmd" {
			script = "\uFEFF" + script
		}
		_, err = tmpFile.WriteString(script)
		err = errors.Join(err, tmpFile.Close())
		if err != nil {
			return
		}

		var cmd exec.Executor
		if containerName != "" {
			var dockerClient *docker.Client
			dockerClient, err = docker.NewClientWithDockerEnv(dockerEnv, docker.WithReachabilityCheck())
			if err != nil {
				return
			}
			defer dockerClient.Close()

			var archive *imports.ImportFile
			archive, err = imports.NewFileImport("/", imports.WithImportFilePath(tmpFilePath, fileName))
			if err != nil {
				return
			}
			defer archive.Close()
			reader := archive.Reader()
			if closer, ok := reader.(io.Closer); ok {
				defer closer.Close()
			}
			containerPath := "/" + fileName
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(dockerClient.Ctx, define.DockerConnectServerTimeout)
				defer cancel()
				if _, err := containerexec.QuickRun(cleanupCtx, dockerClient.Client, containerName, "rm", "-f", containerPath); err != nil {
					slog.Warn("cron remove container script", "taskID", task.ID, "error", err)
				}
			}()
			err = dockerClient.ContainerImport(runCtx, containerName, "/", reader)
			if err != nil {
				return
			}
			// 直接执行文件以保留 shebang；脚本正文不参与 -c 命令解析。
			cmd, err = containerexec.New(
				containerexec.WithDockerClient(dockerClient.Client),
				containerexec.WithContainerName(containerName),
				containerexec.WithCommandName(entryShell),
				containerexec.WithArgs("-c", `chmod +x "$0" && "$0"`, containerPath),
				containerexec.WithCtx(runCtx),
			)
		} else {
			_ = os.Chmod(tmpFilePath, 0755)
			globalEnv := dockerEnv.CommandEnv()
			globalEnv = append(globalEnv, function.PluckArrayWalk(task.Setting.Environment, func(i types.EnvItem) (string, bool) {
				// 这里需要根据传入的环境变量，再展开一次
				return fmt.Sprintf("%s=%s", i.Name, os.Expand(i.Value, func(s string) string {
					if ctx.Environment == nil {
						return i.Value
					}
					if v, _, ok := function.PluckArrayItemWalk(ctx.Environment, func(item types.EnvItem) bool {
						return item.Name == s
					}); ok {
						return v.Value
					} else {
						return i.Value
					}
				})), true
			})...)

			commandArgs := []string{tmpFilePath}
			switch entryShell {
			case "cmd":
				commandArgs = []string{"/C", tmpFilePath}
			case "powershell":
				commandArgs = []string{"-ExecutionPolicy", "Bypass", "-File", tmpFilePath}
			}
			cmd, err = local.New(
				local.WithCommandName(entryShell),
				local.WithArgs(commandArgs...),
				local.WithEnv(globalEnv),
				local.WithCtx(runCtx),
			)
		}
		if err != nil {
			return
		}
		buffer := new(bytes.Buffer)
		out, err := cmd.RunInReadPip()
		if err != nil {
			_ = cmd.Close()
			return
		}
		defer out.Close()
		w := io.MultiWriter(buffer, os.Stdout)
		_, err = io.Copy(w, out)
		ctx.Output = buffer.String()
	}))
	option = append(option, crontab.WithRunFunc(func(ctx *crontab.RunFuncContext) {
		log := &entity.CronLog{
			CronID: task.ID,
			Value: &accessor.CronLogValueOption{
				Error:   "",
				RunTime: ctx.StartTime,
				UseTime: time.Now().Sub(ctx.StartTime).Seconds(),
				Message: ctx.Output,
			},
		}
		if ctx.Err != nil {
			log.Value.Error = ctx.Err.Error()
		}
		_ = dao.CronLog.Create(log)

		keepLogTotal := task.Setting.KeepLogTotal
		if keepLogTotal <= 0 {
			keepLogTotal = 10
		}
		logIds := make([]int32, 0)
		_ = dao.CronLog.Where(dao.CronLog.CronID.Eq(task.ID)).Order(dao.CronLog.ID.Desc()).Limit(keepLogTotal).Pluck(dao.CronLog.ID, &logIds)
		if len(logIds) >= keepLogTotal {
			_, _ = dao.CronLog.Where(dao.CronLog.CronID.Eq(task.ID)).Where(dao.CronLog.ID.NotIn(logIds...)).Delete()
		}
		return
	}))
	cronJob := crontab.New(option...)
	return crontab.Client.AddJob(cronJob, function.PluckArrayWalk(task.Setting.Expression, func(item accessor.CronSettingExpression) (string, bool) {
		return item.ToString(), true
	})...)
}
