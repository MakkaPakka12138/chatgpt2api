package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/basketikun/chatgpt2api/internal/service"
	"gopkg.in/yaml.v3"
)

// migrateLegacy 实现 `chatgpt2api migrate-legacy`：把原 Python 版的 config.json 与
// accounts.json 迁移到当前目录的 config.yaml 和数据库（DATABASE_URL，默认 data/chatgpt2api.db）。
// 原文件只读；图片目录请直接复制到 data/images，首次打开图库时会自动建立索引。
func migrateLegacy(args []string) error {
	flags := flag.NewFlagSet("migrate-legacy", flag.ContinueOnError)
	legacyConfig := flags.String("config", "", "原 config.json 路径")
	legacyData := flags.String("data", "", "原 data 目录（读取其中的 accounts.json）")
	output := flags.String("output", "config.yaml", "要生成的 config.yaml")
	imageModel := flags.String("image-model", "gpt-image-2", "对外生图模型名")
	force := flags.Bool("force", false, "覆盖已存在且已设置管理员密钥的 config.yaml")
	dryRun := flags.Bool("dry-run", false, "只检查并输出迁移结果，不写入")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *legacyConfig == "" || *legacyData == "" {
		return errors.New("用法：chatgpt2api migrate-legacy -config <原 config.json> -data <原 data 目录> [-output config.yaml] [-dry-run]")
	}
	values, configReport, err := service.LegacyConfig(*legacyConfig, *imageModel)
	if err != nil {
		return err
	}
	accounts, accountReport, err := service.LegacyAccounts(filepath.Join(*legacyData, "accounts.json"))
	if err != nil {
		return err
	}
	if !*dryRun {
		if err := writeLegacyConfig(*output, values, *force); err != nil {
			return err
		}
		if _, err := config.Load(*output); err != nil {
			return fmt.Errorf("生成的 config.yaml 无法加载：%w", err)
		}
		databaseURL := os.Getenv("DATABASE_URL")
		if databaseURL == "" {
			databaseURL = "sqlite:///" + filepath.Join("data", "chatgpt2api.db")
		}
		repo, err := repository.Open(databaseURL)
		if err != nil {
			return err
		}
		defer repo.Close()
		added, updated, err := repo.SaveAccounts(context.Background(), accounts)
		if err != nil {
			return err
		}
		accountReport.Added, accountReport.Updated = added, updated
	}
	summary, _ := json.MarshalIndent(map[string]any{"dry_run": *dryRun, "config": configReport, "accounts": accountReport}, "", "  ")
	fmt.Println(string(summary))
	return nil
}

func writeLegacyConfig(path string, values map[string]any, force bool) error {
	if data, err := os.ReadFile(path); err == nil && !force {
		var current map[string]any
		if yaml.Unmarshal(data, &current) == nil {
			if key, _ := current["api-key"].(string); key != "" {
				return fmt.Errorf("%s 已设置管理员密钥，确认要覆盖请加 -force", path)
			}
		}
	}
	data, err := yaml.Marshal(values)
	if err != nil {
		return err
	}
	// 绑定挂载的单个文件不能被替换，只能原地写入。
	return os.WriteFile(path, data, 0600)
}
