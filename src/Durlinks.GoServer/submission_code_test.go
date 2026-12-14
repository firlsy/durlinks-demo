package main

import (
	"regexp"
	"testing"
	"time"
)

// The UI-facing submission ID must read S{YYYYMMDD} + 4 digits, never the sequential S000123.
func TestNewSubmissionCodeFormat(t *testing.T) {
	at := time.Date(2026, 12, 3, 18, 42, 0, 0, time.Local)
	pattern := regexp.MustCompile(`^S20261203\d{4}$`)
	seen := map[string]bool{}
	for i := 0; i < 300; i++ {
		code, err := newSubmissionCode(at)
		if err != nil {
			t.Fatalf("生成编号失败: %v", err)
		}
		if !pattern.MatchString(code) {
			t.Fatalf("编号应为 S+年月日+4位数字，实际 %q", code)
		}
		seen[code] = true
	}
	// Random, not sequential: 300 draws over 10000 values must produce plenty of distinct
	// codes. A sequential implementation would collapse into a single code here.
	if len(seen) < 100 {
		t.Fatalf("编号随机性不足：300 次只出现 %d 个不同编号", len(seen))
	}
}

func TestBatchCodePrefersStoredCode(t *testing.T) {
	if got := batchCode(7, "S202612030042"); got != "S202612030042" {
		t.Fatalf("应优先使用库里的编号，实际 %q", got)
	}
	// Batches the startup backfill could not reach keep the old display format.
	if got := batchCode(7, ""); got != "S000007" {
		t.Fatalf("缺失编号应回退到旧格式，实际 %q", got)
	}
}

// A submitted batch stores its code, and every read path returns that same value.
func TestCreateSubmissionStoresCode(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}

	codes := map[string]bool{}
	for i := 0; i < 5; i++ {
		tx, err := a.db.sql.Begin()
		if err != nil {
			t.Fatal(err)
		}
		id, code, err := a.createSubmission(tx, "203.0.113.7", "test-agent", *libID, 1, "[]")
		if err != nil {
			tx.Rollback()
			t.Fatalf("创建投稿失败: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`^S\d{12}$`).MatchString(code) {
			t.Fatalf("编号格式不符: %q", code)
		}
		if codes[code] {
			t.Fatalf("同一次运行出现了重复编号: %q", code)
		}
		codes[code] = true

		var stored string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Code" FROM "Submissions" WHERE "Id" = ?`), id).Scan(&stored); err != nil {
			t.Fatalf("读取编号失败: %v", err)
		}
		if stored != code {
			t.Fatalf("入库编号 %q 与返回值 %q 不一致", stored, code)
		}
	}

	batches, total, _, err := a.querySubmissionBatches(-1, 1, 20, "")
	if err != nil {
		t.Fatalf("查询投稿列表失败: %v", err)
	}
	if total != len(codes) {
		t.Fatalf("投稿批次数量应为 %d，实际 %d", len(codes), total)
	}
	for _, b := range batches {
		if !codes[b.Code] {
			t.Fatalf("列表里的编号 %q 不是本次生成的值", b.Code)
		}
	}

	if batches[0].Code == "" {
		t.Fatal("列表编号不应为空")
	}
	detail, err := a.getSubmissionDetail(batches[0].ID)
	if err != nil || detail == nil {
		t.Fatalf("读取投稿详情失败: %v", err)
	}
	if detail.Batch.Code != batches[0].Code {
		t.Fatalf("详情编号 %q 与列表 %q 不一致", detail.Batch.Code, batches[0].Code)
	}
}

// Upgrading an existing database must give old batches a code carrying their own submission
// date, and running the backfill again must not renumber anything.
func TestBackfillSubmissionCodes(t *testing.T) {
	a := newTestApp(t)
	libID, err := a.db.resolveLibraryID(nil)
	if err != nil || libID == nil {
		t.Fatalf("取默认发布库失败: %v", err)
	}
	// A legacy row: inserted the pre-v1.8.33 way, with no code at all.
	created := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	res, err := a.db.sql.Exec(a.db.Rebind(`INSERT INTO "Submissions"
		("Ip","UserAgent","LibraryId","ItemCount","Status","Content","CreatedAt") VALUES (?,?,?,?,?,?,?)`),
		"198.51.100.4", "", *libID, 1, BatchPending, "", created)
	if err != nil {
		t.Fatal(err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	if err := a.db.backfillSubmissionCodes(); err != nil {
		t.Fatalf("回填编号失败: %v", err)
	}
	readCode := func() string {
		var code string
		if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT "Code" FROM "Submissions" WHERE "Id" = ?`), id64).Scan(&code); err != nil {
			t.Fatalf("读取回填编号失败: %v", err)
		}
		return code
	}
	code := readCode()
	// The date part comes from the batch's own CreatedAt (local day), not from today.
	if !regexp.MustCompile(`^S20260105\d{4}$`).MatchString(code) {
		t.Fatalf("回填编号应带原始提交日期，实际 %q", code)
	}

	if err := a.db.backfillSubmissionCodes(); err != nil {
		t.Fatalf("二次回填失败: %v", err)
	}
	if again := readCode(); again != code {
		t.Fatalf("回填应幂等，%q 被改写为 %q", code, again)
	}
}
