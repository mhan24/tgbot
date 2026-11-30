package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

//go:embed scripts/command_descriptions.json
var commandMenuJSON []byte

// Keep the order of the deployed command list when adding missing commands.
func menuDescriptions() ([]string, map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(commandMenuJSON))
	if _, err := dec.Token(); err != nil {
		return nil, nil, err
	}
	var order []string
	descriptions := map[string]string{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		name, ok := key.(string)
		if !ok {
			return nil, nil, errors.New("invalid command name")
		}
		var desc string
		if err = dec.Decode(&desc); err != nil {
			return nil, nil, err
		}
		order = append(order, name)
		descriptions[name] = desc
	}
	return order, descriptions, nil
}

func updateCommands(api Telegram, group int64) error {
	checked, updated, err := syncCommandMenus(api, group, time.Sleep)
	if err == nil {
		fmt.Printf("Menu variants checked: %d; updated: %d\n", checked, updated)
	}
	return err
}

func syncCommandMenus(api Telegram, group int64, sleep func(time.Duration)) (int, int, error) {
	order, descriptions, err := menuDescriptions()
	if err != nil {
		return 0, 0, err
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
			next := make([]any, 0, len(order))
			exists := map[string]bool{}
			for _, item := range old {
				name := str(obj(item)["command"])
				if desc, ok := descriptions[name]; ok {
					next = append(next, M{"command": name, "description": desc})
					exists[name] = true
				}
			}
			for _, name := range order {
				if !exists[name] {
					next = append(next, M{"command": name, "description": descriptions[name]})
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
