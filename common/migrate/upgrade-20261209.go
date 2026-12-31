package migrate

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
)

type Upgrade20261209 struct{}

func (Upgrade20261209) Version() string { return "2026-12-09" }

func (self Upgrade20261209) Upgrade() error {
	db, err := facade.GetDbFactory().Channel("default")
	if err != nil {
		return err
	}
	var taskList []struct {
		ID     int32
		Source string
	}
	err = db.Table(entity.TableNameCompose).Select("id, json_extract(setting, '$.store') AS source").
		Where("json_type(setting, '$.store') = 'text'").Scan(&taskList).Error
	if err != nil || len(taskList) == 0 {
		return err
	}
	var storeList []legacyStoreSource
	err = db.Table(entity.TableNameStore).Select("title, name, json_extract(setting, '$.type') AS type, json_extract(setting, '$.url') AS url").Scan(&storeList).Error
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, task := range taskList {
		store := self.parseStore(task.Source, storeList)
		if store == nil {
			// 原值可能包含凭据，只备份到当前库，不写日志或接口响应。
			_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS ims_compose_store_legacy (
				compose_id INTEGER NOT NULL, source TEXT NOT NULL, PRIMARY KEY (compose_id, source))`)
			if err != nil {
				return fmt.Errorf("create legacy Compose store backup: %w", err)
			}
			_, err = tx.Exec(`INSERT INTO ims_compose_store_legacy (compose_id, source) VALUES (?, ?)
				ON CONFLICT (compose_id, source) DO NOTHING`, task.ID, task.Source)
			if err != nil {
				return fmt.Errorf("back up legacy Compose store %d: %w", task.ID, err)
			}
			slog.Warn("unrecognized legacy Compose store", "id", task.ID)
			store = &accessor.ComposeStoreOption{}
		}
		value, err := json.Marshal(store)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE ims_compose SET setting = json_set(setting, '$.store', json(?))
			WHERE id = ? AND json_type(setting, '$.store') = 'text' AND json_extract(setting, '$.store') = ?`, string(value), task.ID, task.Source)
		if err != nil {
			return fmt.Errorf("migrate legacy Compose store %d: %w", task.ID, err)
		}
	}
	return tx.Commit()
}

type legacyStoreSource struct {
	Title string
	Name  string
	Type  string
	Url   string
}

func (Upgrade20261209) parseStore(source string, storeList []legacyStoreSource) *accessor.ComposeStoreOption {
	if source == "" {
		return nil
	}
	// 旧记录存的是标题而不是标识。按原写入格式和已保存的地址匹配，地址内的 @ 不作为分隔符。
	var match *accessor.ComposeStoreOption
	for _, store := range storeList {
		for i, prefix := range []string{store.Title, store.Type + ":" + store.Title, store.Title + ":" + store.Type} {
			rest, ok := strings.CutPrefix(source, prefix+"@"+store.Url)
			if !ok || (i != 0 && rest == "") {
				continue
			}
			app := ""
			if rest != "" {
				app, ok = strings.CutPrefix(rest, "@")
				if !ok || strings.Contains(app, "@") {
					continue
				}
			}
			candidate := accessor.ComposeStoreOption{Type: store.Type, Name: store.Name, Url: store.Url, AppName: app}
			if match != nil && match.Name != candidate.Name {
				return nil
			}
			match = &candidate
		}
	}
	if match != nil {
		return match
	}

	header, address, ok := strings.Cut(source, "@")
	if !ok || address == "" {
		return nil
	}
	// 商店已移除或改名时，不把标题冒充 Name。无类型的旧格式没有标记应用名是否存在。
	if !strings.Contains(header, ":") {
		if strings.Contains(address, "@") {
			return nil
		}
		return &accessor.ComposeStoreOption{Url: address}
	}
	storeType := ""
	for _, t := range []string{define.StoreTypeDPanel, define.StoreTypeOnePanel, define.StoreTypeOnePanelLocal, define.StoreTypeOnePanelNetwork,
		define.StoreTypePortainer, define.StoreTypeCasaOs, define.StoreTypeBaoTa, define.StoreTypeBaoTaNetwork, "aapanel"} {
		if strings.HasPrefix(header, t+":") || strings.HasSuffix(header, ":"+t) {
			if storeType != "" {
				return nil
			}
			storeType = t
		}
	}
	i := strings.LastIndexByte(address, '@')
	if storeType == "" || i < 0 {
		return nil
	}
	return &accessor.ComposeStoreOption{Type: storeType, Url: address[:i], AppName: address[i+1:]}
}
