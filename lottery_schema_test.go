package main

import (
	"path/filepath"
	"testing"
)

func TestClosedLotteryWorkIsRemovedWithoutTouchingOpenDraw(t *testing.T) {
	f := newLotteryChatTest(t)
	s := f.b.lotteries
	closed := activityTestDraw(t, f.b, lotteryOptions{Pin: true, MinMessages: 1}, 2)
	active := f.targetDraw(900, lotteryOptions{PublishSet: true, PublishChat: f.b.group, MinMessages: 1}, "")
	if _, err := s.db.Exec("UPDATE lotteries SET options=json_set(options,'$.Pin',1),card=101 WHERE id=?", active.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.recordActivity(f.b.group, 7, 110, 100, "有效群发言"); err != nil {
		t.Fatal(err)
	}
	check := func(id int64, want int) {
		t.Helper()
		var pins, speakers, balance int
		if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM lottery_pins WHERE lottery=?),
			(SELECT count(*) FROM lottery_speakers WHERE lottery=?),
			(SELECT balance FROM lottery_accounts WHERE chat=? AND uid=7)`, id, id, f.b.group).Scan(&pins, &speakers, &balance); err != nil || pins != want || speakers != want || balance != 1 {
			t.Fatal(id, pins, speakers, balance, err)
		}
	}
	check(closed.ID, 1)
	check(active.ID, 1)
	if _, err := s.Finish(closed.Chat, closed.ID, true, 101); err != nil {
		t.Fatal(err)
	}
	check(closed.ID, 0)
	check(active.ID, 1)
	// Old databases can already hold work for previously settled draws.
	if _, err := s.db.Exec("INSERT INTO lottery_pins(lottery,chat,card) VALUES(?,?,100); INSERT INTO lottery_speakers VALUES(?,7,1)", closed.ID, closed.Chat, closed.ID); err != nil {
		t.Fatal(err)
	}
	f.start()
	s = f.b.lotteries
	check(closed.ID, 0)
	check(active.ID, 1)
}

func TestUpgradeExistingDrawAndTickets(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "live.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA foreign_keys=ON; CREATE TABLE lotteries(
		id INTEGER PRIMARY KEY,chat INTEGER,source_chat INTEGER,source INTEGER,card INTEGER DEFAULT 0,
		prize TEXT NOT NULL, keyword TEXT NOT NULL DEFAULT '',slots INTEGER,deadline INTEGER,target INTEGER,entrants INTEGER DEFAULT 0,
		state TEXT DEFAULT 'open',winners TEXT DEFAULT '[]',shown_state TEXT DEFAULT 'open',shown_count INTEGER DEFAULT 0,
		UNIQUE(chat,source_chat,source), CHECK ((deadline>0 AND target=0) OR (deadline=0 AND target>=slots)));
	CREATE TABLE lottery_entries(lottery INTEGER REFERENCES lotteries(id),uid INTEGER,name TEXT,ticket INTEGER,PRIMARY KEY(lottery,uid),UNIQUE(lottery,ticket));
	CREATE TRIGGER lottery_count_entry AFTER INSERT ON lottery_entries BEGIN UPDATE lotteries SET entrants=entrants+1 WHERE id=NEW.lottery; END;
	INSERT INTO lotteries(id,chat,source_chat,source,card,prize,keyword,slots,deadline,target) VALUES(51,-88,77,991,992,'月卡','开张',1,0,2);
	INSERT INTO lottery_entries VALUES(51,77,'原成员',1);
	UPDATE lotteries SET shown_count=entrants WHERE id=51;
	INSERT INTO lotteries(id,chat,source_chat,source,card,prize,slots,deadline,target,state,shown_state,winners)
	VALUES(40,-88,77,501,502,'上期奖品',1,1000,0,'drawn','drawn','[{"UID":18,"Name":"上期得主"}]');
	CREATE TABLE lottery_drafts(chat INTEGER,owner INTEGER,source INTEGER,prompt INTEGER,step TEXT,prize TEXT,keyword TEXT,slots INTEGER,mode TEXT,draw_when TEXT,updated INTEGER,PRIMARY KEY(chat,owner));
	INSERT INTO lottery_drafts VALUES(77,77,551,552,'slots','年卡','',0,'','',unixepoch());`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := newLotteryStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if dirty, err := s.Dirty(-88); err != nil || len(dirty) != 1 || dirty[0] != 51 {
		t.Fatal("only the ongoing card should need the new rule", dirty, err)
	}
	if err := s.Published(-88, 51, "open", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := newLotteryStore(db); err != nil {
		t.Fatal(err)
	}
	if dirty, err := s.Dirty(-88); err != nil || len(dirty) != 0 {
		t.Fatal("restarting should not repeat the card update", dirty, err)
	}
	if previous, err := s.Get(-88, 40); err != nil || previous.State != "drawn" || len(previous.Winners) != 1 || previous.Winners[0].UID != 18 {
		t.Fatal("finished draw changed during the upgrade", previous, err)
	}
	d, err := s.Draft(77, 77)
	if err != nil || d.Prize != "年卡" || d.Prompt != 552 {
		t.Fatal(d, err)
	}
	r, err := s.ByCard(-88, 992)
	if err != nil || r.ID != 51 || r.Count != 1 || r.Keyword != "开张" {
		t.Fatal(r, err)
	}
	if result, err := s.Join(-88, r.ID, 222, "新成员", 5000); err != nil || result != "joined" {
		t.Fatal(result, err)
	}
	if _, err := db.Exec("INSERT INTO lottery_avatar_checks(lottery,uid,has_photo) VALUES(51,77,0),(51,222,1)"); err != nil {
		t.Fatal(err)
	}
	r, err = s.Finish(-88, r.ID, false, 5001)
	if err != nil || r.State != "drawn" || r.Count != 2 || len(r.Winners) != 1 || r.Winners[0].UID != 222 {
		t.Fatal(r, err)
	}
	if _, err := newLotteryStore(db); err != nil {
		t.Fatal(err)
	}
	var violations int
	if err := db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&violations); err != nil || violations != 0 {
		t.Fatal(violations, err)
	}
}

func TestRecoverUnpublishedLotteryDuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lottery.db")
	s := testLotteryStore(t, path)
	const group = -33
	for source := int64(1); source <= 3; source++ {
		if _, err := s.Create(group, source, source, "礼品", 1, 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO lottery_signings(lottery,duration,preview,expires) VALUES(1,1800,5,9);
		INSERT INTO lottery_drafts(chat,owner,source,step,draw_when) VALUES(2,2,2,'closed','2h')`); err != nil {
		t.Fatal(err)
	}
	s = testLotteryStore(t, path)
	for i, seconds := range []int64{1800, 7200, 60} {
		source := int64(i + 1)
		r, err := s.Get(group, source)
		if err != nil || r.Options.DurationSeconds != seconds {
			t.Fatal("lost registration window", source, r.Options.DurationSeconds, err)
		}
		if err = s.ReplaceCard(group, r.ID, 0, 300+source, 10000); err != nil {
			t.Fatal(err)
		}
		if r, err = s.Get(group, source); err != nil || r.Deadline != 10000+seconds {
			t.Fatal("wrong first publication deadline", r, err)
		}
	}
}
