package main

import (
	"errors"
	"fmt"
	"reflect"
	"time"
)

// Preserve each deployed menu's order and append missing commands in this order.
var commandMenu = []struct{ name, description string }{
	{"start", "私聊开始使用机器人"},
	{"help", "查看机器人功能与入群验证规则"},
	{"rate", "汇率换算，例如 /rate 100 USD CNY"},
	{"bin", "查询卡 BIN 信息，例如 /bin 45717360"},
	{"whitelist", "广告白名单：add / remove / list（仅管理员）"},
	{"clearwarn", "清空成员的广告警告（仅管理员）"},
	{"create", "创建抽奖，选择发布群、频道及是否置顶报名卡（管理员）"},
	{"points", "查看发言积分和可用余额"},
	{"winlist", "查看抽奖进度或中奖名单"},
	{"cancel", "放弃当前草稿，或按编号取消抽奖（仅管理员）"},
}

func updateCommands(api Telegram, group int64) error {
	checked, updated, err := syncCommandMenus(api, group, time.Sleep)
	if err == nil {
		fmt.Printf("Menu variants checked: %d; updated: %d\n", checked, updated)
	}
	return err
}

func syncCommandMenus(api Telegram, group int64, sleep func(time.Duration)) (int, int, error) {
	descriptions := make(map[string]string, len(commandMenu))
	for _, cmd := range commandMenu {
		descriptions[cmd.name] = cmd.description
	}
	call := func(method string, data M) (any, error) {
		for attempt := 1; ; attempt++ {
			result, err := api.Call(method, data)
			var apiErr *APIError
			if err == nil || attempt == 4 || errors.As(err, &apiErr) && (apiErr.Permanent() || apiErr.Code == 401) {
				return result, err
			}
			sleep(telegramRetryDelay(err, time.Duration(attempt)*time.Second))
		}
	}
	scopes := []M{{"type": "default"}, {"type": "all_private_chats"}, {"type": "all_group_chats"},
		{"type": "all_chat_administrators"}, {"type": "chat", "chat_id": group}, {"type": "chat_administrators", "chat_id": group}}
	result, err := call("getChatAdministrators", M{"chat_id": group})
	if err != nil {
		return 0, 0, err
	}
	admins, ok := result.([]any)
	if !ok {
		return 0, 0, errors.New("invalid administrator list")
	}
	for _, member := range admins {
		user := obj(obj(member)["user"])
		if !flag(user["is_bot"]) && num(user["id"]) != 0 {
			scopes = append(scopes, M{"type": "chat_member", "chat_id": group, "user_id": num(user["id"])})
		}
	}
	checked, updated := 0, 0
	for _, scope := range scopes {
		for _, lang := range []string{"", "en", "zh"} {
			args := M{"scope": scope, "language_code": lang}
			result, err := call("getMyCommands", args)
			if err != nil {
				return checked, updated, err
			}
			old, ok := result.([]any)
			if !ok {
				return checked, updated, errors.New("invalid command list")
			}
			checked++
			if len(old) == 0 && (scope["type"] != "default" || lang != "") {
				continue
			}
			next := make([]any, 0, len(commandMenu))
			exists := map[string]bool{}
			for _, item := range old {
				name := str(obj(item)["command"])
				if desc, ok := descriptions[name]; ok {
					next = append(next, M{"command": name, "description": desc})
					exists[name] = true
				}
			}
			for _, cmd := range commandMenu {
				if !exists[cmd.name] {
					next = append(next, M{"command": cmd.name, "description": cmd.description})
				}
			}
			if reflect.DeepEqual(old, next) {
				continue
			}
			_, err = call("setMyCommands", M{"scope": scope, "language_code": lang, "commands": next})
			if err != nil {
				return checked, updated, err
			}
			confirmed, err := call("getMyCommands", args)
			if err != nil {
				return checked, updated, err
			}
			if !reflect.DeepEqual(confirmed, next) {
				return checked, updated, fmt.Errorf("setMyCommands readback mismatch for %s/%q", str(scope["type"]), lang)
			}
			updated++
		}
	}
	return checked, updated, nil
}
