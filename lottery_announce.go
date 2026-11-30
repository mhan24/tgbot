package main

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"strings"
	"time"
)

func lotteryAnnouncementText(r lotteryRecord) string {
	var text strings.Builder
	fmt.Fprintf(&text, "📣 <b>抽奖 #%d 已开奖</b>", r.ID)
	if len(r.Options.Prizes) == 0 {
		fmt.Fprintf(&text, "\n奖品：%s", html.EscapeString(r.Prize))
	}
	if len(r.Winners) == 0 {
		if r.Count == 0 {
			text.WriteString("\n\n本场无人报名。")
		} else {
			text.WriteString("\n\n本场无人符合中奖条件。")
		}
	} else {
		text.WriteString("\n\n🏆 <b>中奖名单</b>")
		for i, w := range r.Winners {
			writeLotteryWinner(&text, i, w)
			if w.Prize != "" {
				fmt.Fprintf(&text, "　%s", html.EscapeString(w.Prize))
			}
		}
	}
	if unawarded := r.Slots - len(r.Winners); unawarded > 0 {
		fmt.Fprintf(&text, "\n剩余 %d 份未抽出。", unawarded)
	}
	return text.String()
}

func lotteryCardLink(chat, card int64) string {
	if chat >= -1000000000000 || card <= 0 {
		return ""
	}
	return fmt.Sprintf("https://t.me/c/%d/%d", -1000000000000-chat, card)
}

func (b *Bot) sendLotteryAnnouncement(a lotteryAnnouncement, r lotteryRecord) (int64, error) {
	text := lotteryAnnouncementText(r)
	params := M{"chat_id": a.Chat, "parse_mode": "HTML", "link_preview_options": M{"is_disabled": true}}
	if link := lotteryCardLink(a.Chat, a.Card); link != "" {
		text += fmt.Sprintf("\n\n<a href=\"%s\">查看原抽奖卡</a>", link)
	} else {
		params["reply_parameters"] = M{"message_id": a.Card, "allow_sending_without_reply": true}
	}
	params["text"] = text
	// The queue honors Telegram's flood wait without blocking the bot's event loop.
	result, err := b.api.Call("sendMessage", params)
	if err != nil {
		return 0, err
	}
	message := obj(result)
	id, ok := telegramNonnegativeInt(message["message_id"])
	if !ok || num(obj(message["chat"])["id"]) != a.Chat {
		return 0, errors.New("Telegram returned an invalid result announcement receipt")
	}
	if id == 0 {
		// Telegram accepted the send. This one-way notice never needs an edit.
		return scheduledAnnouncement, nil
	}
	return id, nil
}

func (b *Bot) syncLotteryAnnouncements() error {
	const batch = 8
	var firstErr error
	for range batch {
		a, err := b.lotteries.claimAnnouncement(b.group, time.Now().Unix())
		if errors.Is(err, sql.ErrNoRows) {
			return firstErr
		}
		if err != nil {
			return errors.Join(firstErr, err)
		}
		r, err := b.lotteries.Get(b.group, a.Lottery)
		if err != nil {
			// The claim already defers this row. Other results can still be delivered.
			if firstErr == nil {
				firstErr = fmt.Errorf("lottery %d announcement: %w", a.Lottery, err)
			}
			continue
		}
		id, sendErr := b.sendLotteryAnnouncement(a, r)
		var retryAt int64
		if sendErr != nil {
			log.Printf("lottery #%d announcement to %d: %v", r.ID, a.Chat, sendErr)
			delay := 30
			var api *APIError
			if errors.As(sendErr, &api) {
				if api.Permanent() {
					delay = 300
				}
				delay = max(delay, api.RetryAfter)
				if api.Code == 429 {
					return errors.Join(firstErr, b.lotteries.delayAnnouncements(a, time.Now().Unix()+int64(delay)))
				}
			}
			retryAt = time.Now().Unix() + int64(delay)
		}
		if err := b.lotteries.finishAnnouncement(a, id, retryAt); err != nil {
			return errors.Join(firstErr, err)
		}
	}
	return firstErr
}
