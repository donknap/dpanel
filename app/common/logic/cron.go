package logic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/crontab"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/exec/local"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/google/uuid"
)

var (
	lock = sync.RWMutex{}
)

const (
	taskFileName       = "dpanel-task-%d.%s"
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
		slog.Info("cron run", "task", task)
		var err error
		var runCtx context.Context
		var runCancel context.CancelFunc
		if task.Setting.ScriptRunTimeout > 0 {
			runCtx, runCancel = context.WithTimeout(context.Background(), time.Second*time.Duration(task.Setting.ScriptRunTimeout))
			defer runCancel()
		}
		if task.Setting.EntryShell == "" {
			task.Setting.EntryShell = "/bin/sh"
		}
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

		globalEnv := make([]string, 0)
		globalEnv = append(globalEnv, dockerEnv.CommandEnv()...)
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

		var commandArgs []string
		if containerName != "" {
			options := []docker.Option{docker.WithReachabilityCheck()}
			if dockerEnv.RemoteType != define.DockerRemoteTypeSock {
				sockName := dockerEnv.GetSockName()
				if strings.HasPrefix(sockName, "unix://") {
					sockName = "unix://" + filepath.Join(filepath.Dir(strings.TrimPrefix(sockName, "unix://")), "cron-"+uuid.NewString()+".sock")
				} else {
					sockName += "-cron-" + uuid.NewString()
				}
				options = append(options, docker.WithSockName(sockName), docker.WithSockProxy())
				for i, item := range globalEnv {
					if name, _, ok := strings.Cut(item, "="); ok && strings.EqualFold(name, "DOCKER_HOST") {
						globalEnv[i] = "DOCKER_HOST=" + sockName
						break
					}
				}
			}
			dockerClient, err := docker.NewClientWithDockerEnv(dockerEnv, options...)
			if err != nil {
				ctx.Err = err
				return
			}
			defer func() {
				dockerClient.Close()
			}()
			script, err := self.scriptTemplate(&scriptTemplateParams{
				Container:     containerName,
				ScriptName:    fmt.Sprintf("%s-%d.sh", strings.Trim(containerName, "/"), task.ID),
				ScriptContent: task.Setting.Script,
				EntryShell:    task.Setting.EntryShell,
			})
			if err != nil {
				ctx.Err = err
				return
			}
			// 在宿主机调用 docker exec 时，固定使用 /bin/sh -c 即可
			commandArgs = []string{"-c", script}
		} else {
			var fileName string
			switch task.Setting.EntryShell {
			case "cmd":
				fileName = fmt.Sprintf(taskFileName, task.ID, "bat")
			case "powershell":
				fileName = fmt.Sprintf(taskFileName, task.ID, "ps1")
			default:
				fileName = fmt.Sprintf(taskFileName, task.ID, "sh")
			}

			tmpFile, err := storage.Local{}.CreateTempFile(fileName)
			if err != nil {
				ctx.Err = err
				return
			}

			tmpFilePath := tmpFile.Name()
			defer os.Remove(tmpFilePath)

			if task.Setting.EntryShell == "powershell" || task.Setting.EntryShell == "cmd" {
				tmpFile.Write([]byte{0xEF, 0xBB, 0xBF})
			}
			if _, err := tmpFile.WriteString(task.Setting.Script); err != nil {
				tmpFile.Close()
				ctx.Err = err
				return
			}
			tmpFile.Close()

			_ = os.Chmod(tmpFilePath, 0755)

			switch task.Setting.EntryShell {
			case "cmd":
				commandArgs = []string{"/C", tmpFilePath}
			case "powershell":
				commandArgs = []string{"-ExecutionPolicy", "Bypass", "-File", tmpFilePath}
			default:
				commandArgs = []string{tmpFilePath}
			}
		}

		options := []local.Option{
			local.WithCommandName(task.Setting.EntryShell),
			local.WithArgs(commandArgs...),
			local.WithEnv(globalEnv),
		}
		// 如果有超时间，则需要独立进程，超时后强制终止掉
		if runCtx != nil {
			//options = append(options, local.WithIndependentProcessGroup())
		}
		cmd, err := local.New(options...)
		if err != nil {
			ctx.Err = err
			return
		}
		if runCtx != nil {
			go func() {
				<-runCtx.Done()
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					slog.Info("cron run timeout", "timeout", task.Setting.ScriptRunTimeout, "task", task)
					_ = cmd.Close()
				}
			}()
		}
		buffer := new(bytes.Buffer)
		out, err := cmd.RunInReadPip()
		if err != nil {
			ctx.Err = err
			return
		}
		defer out.Close()
		w := io.MultiWriter(buffer, os.Stdout)
		_, err = io.Copy(w, out)
		if err != nil {
			ctx.Err = err
			return
		}
		ctx.Output = buffer.String()
		ctx.Err = err
		return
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

type scriptTemplateParams struct {
	Container     string `json:"container"`
	ScriptContent string `json:"scriptContent"`
	EntryShell    string `json:"entryShell"`
	ScriptName    string `json:"scriptName"`
}

const scriptTemplateStr = `docker exec {{ .container }} {{ .entryShell }} -c 'cat > /{{ .scriptName }} << "EOF"
{{ .scriptContent }}
EOF
chmod +x /{{ .scriptName }}
/{{ .scriptName }}
rm -f /{{ .scriptName }}'
`

func (self Cron) scriptTemplate(params *scriptTemplateParams) (string, error) {
	buffer := new(bytes.Buffer)
	tmpl := template.Must(template.New("docker-exec-script").Parse(scriptTemplateStr))
	// The script is embedded in a single-quoted sh -c argument, so any single
	// quote in it must be written as '\'' or it ends the quoting early.
	quoted := *params
	quoted.ScriptContent = strings.ReplaceAll(params.ScriptContent, "'", `'\''`)
	err := tmpl.Execute(buffer, function.StructToMap(&quoted))
	return buffer.String(), err
}
