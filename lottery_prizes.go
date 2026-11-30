package main

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"
)

type lotteryPrize struct {
	Name  string
	Count int
}

func splitLotteryPrize(line string) (name, count string, found bool) {
	i := strings.LastIndexAny(line, "×*")
	if i < 0 {
		return "", "", false
	}
	_, size := utf8.DecodeRuneInString(line[i:])
	return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+size:]), true
}

func parseLotteryPrizes(value string) ([]lotteryPrize, error) {
	var prizes []lotteryPrize
	seen := map[string]bool{}
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, quantity, found := splitLotteryPrize(line)
		if !found {
			return nil, errors.New("请每行填写一种奖品和数量，例如「月卡 × 2」。")
		}
		if name == "" || utf8.RuneCountInString(name) > 40 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return nil, errors.New("每种奖品名称请填写 1 到 40 个字。")
		}
		count, err := lotterySlots(quantity)
		if err != nil {
			return nil, errors.New("每种奖品数量请填写 1 到 20 之间的整数。")
		}
		if seen[name] {
			return nil, errors.New("同一种奖品请合并数量，写在一行。")
		}
		seen[name] = true
		prizes = append(prizes, lotteryPrize{name, count})
	}
	if lotteryPrizeSlots(prizes) == 0 {
		return nil, errors.New("每场抽奖的奖品总数为 1 到 20 份。")
	}
	return prizes, nil
}

func lotteryPrizeSlots(prizes []lotteryPrize) int {
	n := 0
	for _, prize := range prizes {
		if prize.Count < 1 || prize.Count > 20-n {
			return 0
		}
		n += prize.Count
	}
	return n
}

func lotteryPrizeList(prizes []lotteryPrize) string {
	lines := make([]string, 0, len(prizes))
	for _, prize := range prizes {
		lines = append(lines, fmt.Sprintf("%s × %d", html.EscapeString(prize.Name), prize.Count))
	}
	return strings.Join(lines, "\n")
}

var errLotteryPhotoChecksIncomplete = errors.New("lottery entrant photo checks are incomplete")

type lotteryWeightGroup struct {
	boosts  uint
	tickets []int64
}

// Entries with the same boost count share a range. Only the total and a scratch
// value are expanded to arbitrary precision, even if thousands of people spent points.
func eligibleLotteryTickets(tx *sql.Tx, r lotteryRecord) ([]int64, error) {
	rows, err := tx.Query(`SELECT c.has_photo, e.ticket, COALESCE(w.boosts,0), CASE WHEN ?1 AND c.has_photo THEN (
		SELECT count(*) FROM lottery_point_spends p WHERE p.lottery=e.lottery AND p.uid=e.uid
	) ELSE 0 END FROM lottery_entries e LEFT JOIN lottery_avatar_checks c ON c.lottery=e.lottery AND c.uid=e.uid
		LEFT JOIN lottery_entry_weights w ON w.lottery=e.lottery AND w.uid=e.uid AND ?1
		WHERE e.lottery=?2 ORDER BY e.ticket`, r.Options.PointCost > 0, r.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	indexes := map[uint]int{}
	var groups []lotteryWeightGroup
	totalEntries, eligible := 0, 0
	for rows.Next() {
		totalEntries++
		var hasPhoto sql.NullBool
		var ticket, boosts, receipts int64
		if err := rows.Scan(&hasPhoto, &ticket, &boosts, &receipts); err != nil {
			return nil, err
		}
		if !hasPhoto.Valid {
			return nil, errLotteryPhotoChecksIncomplete
		}
		if !hasPhoto.Bool {
			continue
		}
		// Reject corrupt exponents before allocating: each doubling has a paid receipt.
		if boosts < 0 || boosts != receipts || int64(uint(boosts)) != boosts {
			return nil, errors.New("lottery boosts differ from paid receipts")
		}
		exp := uint(boosts)
		i, found := indexes[exp]
		if !found {
			i = len(groups)
			indexes[exp] = i
			groups = append(groups, lotteryWeightGroup{boosts: exp})
		}
		groups[i].tickets = append(groups[i].tickets, ticket)
		eligible++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if totalEntries != r.Count {
		return nil, errors.New("lottery entrant count changed during draw")
	}
	var total, weight big.Int
	for _, group := range groups {
		weight.Lsh(weight.SetInt64(int64(len(group.tickets))), group.boosts)
		total.Add(&total, &weight)
	}
	seats := min(r.Slots, eligible)
	tickets := make([]int64, 0, seats)
	for range seats {
		offset, err := rand.Int(rand.Reader, &total)
		if err != nil {
			return nil, err
		}
		ticket, boosts, err := takeWeightedTicket(groups, offset)
		if err != nil {
			return nil, err
		}
		tickets = append(tickets, ticket)
		weight.Lsh(weight.SetInt64(1), boosts)
		total.Sub(&total, &weight)
	}
	return tickets, nil
}

// Each ticket in a group owns 2^boosts consecutive positions. Taking it removes all its positions.
func takeWeightedTicket(groups []lotteryWeightGroup, offset *big.Int) (int64, uint, error) {
	var mass big.Int
	for i := range groups {
		group := &groups[i]
		n := len(group.tickets)
		mass.Lsh(mass.SetInt64(int64(n)), group.boosts)
		if offset.Cmp(&mass) < 0 {
			index := offset.Rsh(offset, group.boosts).Int64()
			ticket := group.tickets[index]
			group.tickets[index] = group.tickets[n-1]
			group.tickets = group.tickets[:n-1]
			return ticket, group.boosts, nil
		}
		offset.Sub(offset, &mass)
	}
	return 0, 0, errors.New("lottery ticket offset outside total weight")
}
