package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type lotteryTarget struct {
	ID    int64
	Label string
}

var telegramTargetName = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)
var telegramMessageNumber = regexp.MustCompile(`^[1-9][0-9]*$`)
var telegramInviteHash = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var errLotteryAddress = errors.New("请发群或频道的 @用户名、t.me 链接或负数 ID。")

// An invite hash alone does not identify its chat in the Bot API.
type lotteryInvite string

func lotteryChatAddress(value string) (any, error) {
	value = strings.TrimSpace(value)
	if n, err := strconv.ParseInt(value, 10, 64); err == nil && n < 0 {
		return n, nil
	}
	if strings.HasPrefix(value, "@") && telegramTargetName.MatchString(value[1:]) {
		return value, nil
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawPath != "" {
		return nil, errLotteryAddress
	}
	host := strings.ToLower(u.Host)
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
	if user, ok := strings.CutSuffix(host, ".t.me"); ok && telegramTargetName.MatchString(user) {
		if len(parts) == 1 && parts[0] == "" {
			parts = nil
		}
		parts = append([]string{user}, parts...)
	} else if host != "t.me" && host != "telegram.me" {
		return nil, errLotteryAddress
	}
	if (len(parts) == 2 && parts[0] == "joinchat") || (len(parts) == 1 && strings.HasPrefix(parts[0], "+")) {
		hash := strings.TrimPrefix(parts[len(parts)-1], "+")
		if !telegramInviteHash.MatchString(hash) {
			return nil, errLotteryAddress
		}
		return lotteryInvite(hash), nil
	}
	if len(parts) > 0 && parts[0] == "c" {
		if len(parts) != 3 && len(parts) != 4 {
			return nil, errLotteryAddress
		}
		for _, part := range parts[1:] {
			if !telegramMessageNumber.MatchString(part) {
				return nil, errLotteryAddress
			}
		}
		channelID, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || channelID > 997852516352 {
			return nil, errLotteryAddress
		}
		// Telegram's Bot API peer ID conversion for channels and supergroups.
		return -1000000000000 - channelID, nil
	}
	if len(parts) >= 2 && parts[0] == "s" {
		parts = parts[1:]
	}
	if len(parts) > 3 || !telegramTargetName.MatchString(parts[0]) {
		return nil, errLotteryAddress
	}
	for _, part := range parts[1:] {
		if !telegramMessageNumber.MatchString(part) {
			return nil, errLotteryAddress
		}
	}
	return "@" + parts[0], nil
}

func (b *Bot) lotteryInviteChat(invite lotteryInvite, kind string) (M, error) {
	for _, known := range []struct {
		id            int64
		kind, address string
	}{{b.group, "group", ""}, {b.channel, "channel", b.channelURL}} {
		if known.id >= 0 || (kind != "" && known.kind != kind) {
			continue
		}
		result, err := b.call("getChat", M{"chat_id": known.id})
		if err != nil {
			continue
		}
		chat := obj(result)
		if num(chat["id"]) != known.id {
			continue
		}
		for _, candidate := range []string{known.address, str(chat["invite_link"])} {
			if ref, err := lotteryChatAddress(candidate); err == nil && ref == invite {
				return chat, nil
			}
		}
	}
	return nil, errors.New("无法从这个邀请链接确认目标。请复制目标中的消息链接（t.me/c/…），或发送数字 ID。频道也可以转发一条原文。")
}

func (b *Bot) lotteryPublishChat(ref any, kind string, pin bool) (M, error) {
	var chat M
	if invite, ok := ref.(lotteryInvite); ok {
		var err error
		chat, err = b.lotteryInviteChat(invite, kind)
		if err != nil {
			return nil, err
		}
	} else {
		result, err := b.call("getChat", M{"chat_id": ref})
		if err != nil {
			return nil, errors.New("机器人无法读取这个目标，请核对地址并将机器人设为管理员。")
		}
		chat = obj(result)
	}
	id := num(chat["id"])
	typ := str(chat["type"])
	if id >= 0 || flag(chat["is_direct_messages"]) || (typ != "group" && typ != "supergroup" && typ != "channel") {
		return nil, errors.New("请选择 Telegram 群组或频道。")
	}
	if n, ok := ref.(int64); ok && n != id {
		return nil, errors.New("Telegram 返回的目标与填写的 ID 不符，请重新选择。")
	}
	if kind == "channel" && typ != "channel" {
		return nil, errors.New("这个地址指向群组，请填写发布频道的地址。")
	}
	if kind == "group" && typ == "channel" {
		return nil, errors.New("这个地址指向频道，请填写发布群的地址。")
	}
	bot, err := b.member(id, b.botID)
	if err != nil || !isAdmin(bot) {
		return nil, fmt.Errorf("请将机器人设为目标 %d 的管理员，再继续发布。", id)
	}
	if typ == "channel" && bot["status"] != "creator" && !flag(bot["can_post_messages"]) {
		return nil, fmt.Errorf("请给机器人在频道 %d 的发布消息权限。", id)
	}
	if pin {
		if err := lotteryPinPermission(id, typ, bot); err != nil {
			return nil, err
		}
	}
	return chat, nil
}

func (b *Bot) resolveLotteryTarget(value, kind string) (lotteryTarget, error) {
	ref, err := lotteryChatAddress(value)
	if err != nil {
		return lotteryTarget{}, err
	}
	chat, err := b.lotteryPublishChat(ref, kind, false)
	if err != nil {
		return lotteryTarget{}, err
	}
	id := num(chat["id"])
	label := strconv.FormatInt(id, 10)
	if name := str(chat["username"]); name != "" {
		label = "@" + name
	}
	if title := str(chat["title"]); title != "" {
		label = title + "（" + label + "）"
	}
	return lotteryTarget{ID: id, Label: label}, nil
}

func lotteryForwardedTarget(msg M, kind string) (string, bool) {
	origin := obj(msg["forward_origin"])
	var chat M
	switch origin["type"] {
	case "channel":
		chat = obj(origin["chat"])
	case "chat":
		chat = obj(origin["sender_chat"])
	default:
		return "", false
	}
	typ := str(chat["type"])
	if (kind == "group" && typ != "group" && typ != "supergroup") || (kind == "channel" && typ != "channel") {
		return "", false
	}
	id := num(chat["id"])
	if id >= 0 {
		return "", false
	}
	return strconv.FormatInt(id, 10), true
}
