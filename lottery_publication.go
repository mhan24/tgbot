package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// The managed chat scopes identities, entries and activity. Telegram message IDs
// belong to the physical destination, which the administrator chooses per draw.
const lotteryCardChatSQL = `(CASE WHEN json_extract(options,'$.PublishSet') THEN
	coalesce(nullif(json_extract(options,'$.PublishChat'),0),json_extract(options,'$.PublishChannel'))
	ELSE chat END)`

// Published links and labels can change on restart without any change to the draw.
func (b *Bot) refreshLotteryCardSettings(tx *sql.Tx) error {
	settings := fmt.Sprintf("%q %q %q", b.username, b.channelURL, b.groupLabel)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(settings)))
	res, err := tx.Exec(`INSERT INTO meta(key,value) VALUES('lottery_card_settings',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE value!=excluded.value`, digest)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	const affected = `chat=? AND state='open' AND card>0 AND
		(json_extract(options,'$.RequireChannel') OR json_extract(options,'$.MinInvites')>0 OR ` + lotteryCardChatSQL + `!=chat)`
	_, err = tx.Exec(`UPDATE lotteries SET shown_count=-1 WHERE `+affected+`;
		UPDATE lottery_partners SET digest='' WHERE done=0 AND card>0 AND lottery IN
		(SELECT id FROM lotteries WHERE `+affected+`);
		UPDATE lottery_signings SET shown=0 WHERE lottery IN
		(SELECT id FROM lotteries WHERE chat=? AND state='open' AND awaiting=1)`, b.group, b.group, b.group)
	return err
}

func (r lotteryRecord) PublicationChat() int64 {
	if !r.Options.PublishSet {
		return r.Chat
	}
	if r.Options.PublishChat != 0 {
		return r.Options.PublishChat
	}
	return r.Options.PublishChannel
}

func (r lotteryRecord) publicationTargets() []int64 {
	dest := []int64{r.PublicationChat()}
	if r.Options.PublishSet && r.Options.PublishChannel != 0 && r.Options.PublishChannel != dest[0] {
		dest = append(dest, r.Options.PublishChannel)
	}
	for _, id := range r.Options.Partners {
		if !slices.Contains(dest, id) {
			dest = append(dest, id)
		}
	}
	return dest
}

func (r lotteryRecord) HasPublicationNotice() bool {
	return r.PublicationChat() != r.Chat || r.Options.PublishChannel != 0 || len(r.Options.Partners) > 0
}

func lotteryPublicationStatus(r lotteryRecord) string {
	switch {
	case r.State == "cancelled":
		return fmt.Sprintf("抽奖 #%d 已取消。", r.ID)
	case r.State == "drawn":
		return fmt.Sprintf("抽奖 #%d 已开奖。发送 /winlist %d 查看结果。", r.ID, r.ID)
	case r.Awaiting:
		return fmt.Sprintf("抽奖 #%d 正在等待联合发布。请把对应链接发给各群或频道的管理员，会签链接 7 天内有效。", r.ID)
	case r.Card == 0:
		return fmt.Sprintf("抽奖 #%d 已确认，报名卡待发布。机器人会自动重试，发送 /winlist %d 查看进度。", r.ID, r.ID)
	default:
		return fmt.Sprintf("抽奖 #%d 已确认发布，可以发送 /winlist %d 查看进度。", r.ID, r.ID)
	}
}

func canAuthorizeLottery(member M, channel, pin bool) bool {
	if member["status"] == "creator" {
		return true
	}
	if !isAdmin(member) {
		return false
	}
	if channel {
		return flag(member["can_post_messages"]) && (!pin || flag(member["can_edit_messages"]))
	}
	return !pin || flag(member["can_pin_messages"])
}

// Approval is checked against Telegram at confirmation, never accepted from button data or saved user input.
func (b *Bot) publicationApprovals(o lotteryOptions, owner int64) (map[int64]bool, error) {
	r := lotteryRecord{Chat: b.group, Options: o}
	if owner <= 0 || r.PublicationChat() >= 0 {
		return nil, errors.New("请先选择发布群或发布频道。")
	}
	if o.PublishSet && o.PublishChannel != 0 && o.PublishChannel == o.PublishChat {
		return nil, errors.New("发布群和发布频道需要分别选择。")
	}
	approved := make(map[int64]bool)
	for _, chat := range r.publicationTargets() {
		if chat == b.group {
			if o.PublishSet && chat == o.PublishChannel {
				return nil, errors.New("发布频道的位置需要填写频道地址。")
			}
			if o.Pin {
				if err := b.validateLotteryPin(chat); err != nil {
					return nil, err
				}
				member, err := b.member(chat, owner)
				if err != nil {
					return nil, errors.New("暂时无法核实你在主群的置顶权限，请重试。")
				}
				if !canAuthorizeLottery(member, false, true) {
					return nil, errors.New("请让有置顶权限的主群管理员发起，或将报名卡改为不置顶。")
				}
			} else if o.PublishSet {
				bot, err := b.member(chat, b.botID)
				if err != nil {
					return nil, errors.New("暂时无法核实机器人在主群的管理员身份，请检查权限后重试。")
				}
				if !isAdmin(bot) {
					return nil, errors.New("请先将机器人设为主群管理员，再确认发布。")
				}
			}
			continue
		}
		info, err := b.partnerChat(chat, o.Pin)
		if err != nil {
			return nil, err
		}
		if o.PublishSet && (chat == o.PublishChannel && info["type"] != "channel" || chat == o.PublishChat && info["type"] == "channel") {
			return nil, errors.New("发布地址的类型已经改变，请重新选择群或频道。")
		}
		if !o.PublishSet || chat != o.PublishChat && chat != o.PublishChannel {
			continue
		}
		member, err := b.member(chat, owner)
		if err != nil {
			var api *APIError
			if errors.As(err, &api) && api.Permanent() {
				continue
			}
			return nil, fmt.Errorf("暂时无法核对你在 %d 的管理员身份，请重试。", chat)
		}
		approved[chat] = canAuthorizeLottery(member, info["type"] == "channel", o.Pin)
	}
	return approved, nil
}

func initLotteryPublication(tx *sql.Tx, r lotteryRecord, owner, preview int64, approvals map[int64]bool) (bool, error) {
	if r.PublicationChat() >= 0 || len(r.Options.Partners) > 5 || (r.Options.PublishSet && r.Options.PublishChannel != 0 && r.Options.PublishChat == r.Options.PublishChannel) {
		return false, errors.New("请检查发布群和发布频道。")
	}
	if !r.HasPublicationNotice() {
		return false, nil
	}
	if preview <= 0 || owner <= 0 {
		return false, errors.New("invalid publication settings")
	}
	if _, err := tx.Exec("INSERT INTO lottery_signings(lottery,duration,preview,expires) VALUES(?,?,?,unixepoch()+604800)", r.ID, r.Options.DurationSeconds, preview); err != nil {
		return false, err
	}
	awaiting := false
	for _, chat := range r.publicationTargets() {
		if chat == r.Chat && !r.Options.PublishSet {
			continue
		}
		if chat >= 0 {
			return false, errors.New("发布目标需要是群或频道。")
		}
		var decision string
		var signer int64
		if chat == r.Chat || (r.Options.PublishSet && (chat == r.Options.PublishChat || chat == r.Options.PublishChannel) && approvals[chat]) {
			decision, signer = "yes", owner
		} else {
			awaiting = true
		}
		if _, err := tx.Exec("INSERT INTO lottery_partners(lottery,chat,token,decision,signer,done) VALUES(?,?,?,?,?,?)", r.ID, chat, rand.Text(), decision, signer, chat == r.Chat); err != nil {
			return false, err
		}
	}
	_, err := tx.Exec("UPDATE lotteries SET awaiting=? WHERE id=?", awaiting, r.ID)
	return awaiting, err
}

// When publishing to several destinations, the original preview reports each
// destination separately. Successful first posts are mirrored by the card trigger.
func (b *Bot) reportLotteryPublication(r lotteryRecord, failed bool) error {
	if !r.HasPublicationNotice() {
		return nil
	}
	_, err := b.db.Exec("UPDATE lottery_partners SET problem=? WHERE lottery=? AND chat=? AND problem!=?", failed, r.ID, r.PublicationChat(), failed)
	return err
}
