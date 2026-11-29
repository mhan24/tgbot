package main

import (
	"path/filepath"
	"testing"
)

func TestUpgradeExistingDrawAndTickets(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "live.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE lotteries(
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
