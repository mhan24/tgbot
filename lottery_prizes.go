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

func parseLotteryPrizes(value string) ([]lotteryPrize, error) {
	var prizes []lotteryPrize
	seen := map[string]bool{}
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		i := strings.LastIndexAny(line, "×*")
		if i < 0 {
			return nil, errors.New("请每行填写一种奖品和数量，例如「月卡 × 2」。")
		}
		_, size := utf8.DecodeRuneInString(line[i:])
		name := strings.TrimSpace(line[:i])
		if name == "" || utf8.RuneCountInString(name) > 40 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return nil, errors.New("每种奖品名称请填写 1 到 40 个字。")
		}
		count, err := lotterySlots(strings.TrimSpace(line[i+size:]))
		if err != nil {
			return nil, errors.New("每种奖品数量请填写 1 到 20 之间的整数。")
		}
		if seen[name] {
			return nil, errors.New("同一种奖品请合并数量，写在一行。")
		}
		seen[name] = true
		prizes = append(prizes, lotteryPrize{name, count})
	}
	if len(prizes) == 0 || lotteryPrizeSlots(prizes) > 20 {
		return nil, errors.New("每场抽奖的奖品总数为 1 到 20 份。")
	}
	return prizes, nil
}

func lotteryPrizeSlots(prizes []lotteryPrize) int {
	n := 0
	for _, prize := range prizes {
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

// Uniform draws need only the selected tickets, even when a timed draw has many entrants.
func uniformLotteryTickets(count, seats int) ([]int64, error) {
	swaps := make(map[int64]int64)
	ticketAt := func(i int64) int64 {
		if seat, ok := swaps[i]; ok {
			return seat
		}
		return i
	}
	tickets := make([]int64, 0, seats)
	for i := range seats {
		remaining := int64(count - i)
		x, err := rand.Int(rand.Reader, big.NewInt(remaining))
		if err != nil {
			return nil, err
		}
		index := x.Int64() + 1
		tickets = append(tickets, ticketAt(index))
		swaps[index] = ticketAt(remaining)
	}
	return tickets, nil
}

type lotteryWeightGroup struct {
	boosts  uint
	tickets []int64
}

// Entries with the same boost count share a range. Only the total and a scratch
// value are expanded to arbitrary precision, even if thousands of people spent points.
func weightedLotteryTickets(tx *sql.Tx, r lotteryRecord, seats int) ([]int64, error) {
	var boosted bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM lottery_entry_weights WHERE lottery=?)", r.ID).Scan(&boosted); err != nil {
		return nil, err
	}
	if !boosted {
		return uniformLotteryTickets(r.Count, seats)
	}
	rows, err := tx.Query(`SELECT e.ticket, COALESCE(w.boosts,0), CASE WHEN w.boosts IS NULL THEN 0 ELSE (
		SELECT count(*) FROM lottery_point_spends p WHERE p.lottery=e.lottery AND p.uid=e.uid
	) END FROM lottery_entries e LEFT JOIN lottery_entry_weights w ON w.lottery=e.lottery AND w.uid=e.uid
		WHERE e.lottery=? ORDER BY e.ticket`, r.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	indexes := map[uint]int{}
	var groups []lotteryWeightGroup
	n := 0
	for rows.Next() {
		var ticket, boosts, receipts int64
		if err := rows.Scan(&ticket, &boosts, &receipts); err != nil {
			return nil, err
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
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if n != r.Count {
		return nil, errors.New("lottery entrant count changed during draw")
	}
	var total, weight big.Int
	for _, group := range groups {
		weight.Lsh(weight.SetInt64(int64(len(group.tickets))), group.boosts)
		total.Add(&total, &weight)
	}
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
