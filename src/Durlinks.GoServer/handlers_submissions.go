package main

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
)

// SubmissionRow 是「投稿管理」列表的一行。
type SubmissionRow struct {
	ID          int
	Title       string
	URL         string
	GroupName   string
	Platform    string
	Tags        []string
	Summary     string
	ExtractCode string
	CreatedAt   string
	LibraryName string
}

// querySubmissions 按状态取投稿列表与总数。
// 已拒绝的条目是软删除的，仍然留在「已拒绝」页签里可查。
func (a *App) querySubmissions(state, page, size int) ([]SubmissionRow, int, error) {
	cond := `l."SubmissionState" = ? AND (l."IsDeleted" = ` + a.db.False() + ` OR l."SubmissionState" = 3)`

	var total int
	if err := a.db.sql.QueryRow(a.db.Rebind(`SELECT COUNT(*) FROM "Links" l WHERE `+cond), state).Scan(&total); err != nil {
		return nil, 0, err
	}
	out := []SubmissionRow{}
	if total == 0 {
		return out, 0, nil
	}
	if page < 1 {
		page = 1
	}
	offset := (page - 1) * size
	rows, err := a.db.sql.Query(a.db.Rebind(`SELECT l."Id",l."Title",l."Url",l."GroupName",
		COALESCE(l."Platform",''),COALESCE(l."Summary",''),COALESCE(l."ExtractCode",''),l."CreatedAt",COALESCE(lib."Name",'')
		FROM "Links" l LEFT JOIN "PublishLibraries" lib ON lib."Id" = l."LibraryId"
		WHERE `+cond+`
		ORDER BY l."CreatedAt" DESC, l."Id" DESC LIMIT ? OFFSET ?`), state, size, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	index := map[int]int{}
	for rows.Next() {
		var (
			r         SubmissionRow
			createdAt any
		)
		if err := rows.Scan(&r.ID, &r.Title, &r.URL, &r.GroupName, &r.Platform, &r.Summary,
			&r.ExtractCode, &createdAt, &r.LibraryName); err != nil {
			return nil, 0, err
		}
		r.CreatedAt = shortTime(createdAt)
		index[r.ID] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) == 0 {
		return out, total, nil
	}

	// 标签一次查完，避免每行一次查询
	ids := make([]string, 0, len(out))
	args := make([]any, 0, len(out))
	for _, r := range out {
		ids = append(ids, "?")
		args = append(args, r.ID)
	}
	tagRows, err := a.db.sql.Query(a.db.Rebind(`SELECT lt."LinkId", t."Name" FROM "LinkTags" lt
		JOIN "Tags" t ON t."Id" = lt."TagId"
		WHERE lt."LinkId" IN (`+strings.Join(ids, ",")+`) ORDER BY t."Name"`), args...)
	if err == nil {
		for tagRows.Next() {
			var id int
			var name string
			if tagRows.Scan(&id, &name) == nil {
				if i, ok := index[id]; ok {
					out[i].Tags = append(out[i].Tags, name)
				}
			}
		}
		tagRows.Close()
	}
	return out, total, nil
}

// countSubmissions 返回各状态待处理数量，供页签与左侧菜单红点使用。
func (a *App) countSubmissions() (map[int]int, error) {
	counts := map[int]int{}
	rows, err := a.db.sql.Query(`SELECT "SubmissionState", COUNT(*) FROM "Links"
		WHERE "SubmissionState" <> 0 AND ("IsDeleted" = ` + a.db.False() + ` OR "SubmissionState" = 3)
		GROUP BY "SubmissionState"`)
	if err != nil {
		return counts, err
	}
	defer rows.Close()
	for rows.Next() {
		var state, n int
		if rows.Scan(&state, &n) == nil {
			counts[state] = n
		}
	}
	return counts, rows.Err()
}

// reviewSubmission 单条审核：状态更新与批次重算必须在同一事务。
// 之前 UPDATE 与 syncBatchStatus() 分两步，崩溃时会留下「条目已审、批次仍待审」。
func (a *App) reviewSubmission(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := pathID(r, "id")
	if !ok {
		writeErr(w, http.StatusNotFound, "投稿不存在")
		return
	}
	tx, err := a.db.sql.Begin()
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	defer tx.Rollback()

	var batchID sql.NullInt64
	if err := tx.QueryRow(a.db.Rebind(`SELECT "SubmissionId" FROM "Links" WHERE "Id" = ?`), id).Scan(&batchID); err != nil && err != sql.ErrNoRows {
		writeInternalErr(w, err)
		return
	}
	var res sql.Result
	state := SubmissionRejected
	if approve {
		state = SubmissionApproved
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsHidden" = `+a.db.False()+`, "SubmissionState" = ?
			WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			state, id, SubmissionPending)
	} else {
		res, err = tx.Exec(a.db.Rebind(`UPDATE "Links" SET "IsDeleted" = `+a.db.True()+`, "IsHidden" = `+a.db.True()+`, "SubmissionState" = ?
			WHERE "Id" = ? AND "SubmissionState" = ? AND "IsDeleted" = `+a.db.False()),
			state, id, SubmissionPending)
	}
	if err != nil {
		writeInternalErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusConflict, "这条投稿已被处理过了")
		return
	}
	if batchID.Valid {
		if err := a.syncBatchStatusQ(tx, int(batchID.Int64)); err != nil {
			writeInternalErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeInternalErr(w, err)
		return
	}
	writeOK(w, map[string]any{"id": id, "state": state})
}

// handleApproveSubmission POST /api/admin/submissions/{id}/approve
// 通过 = 取消隐藏，链接立刻出现在用户端（投稿时已排在最前）。
func (a *App) handleApproveSubmission(w http.ResponseWriter, r *http.Request) {
	a.reviewSubmission(w, r, true)
}

// handleRejectSubmission POST /api/admin/submissions/{id}/reject
// 拒绝 = 软删除并标记状态，用户端永远不会出现；记录仍留在「已拒绝」页签里。
func (a *App) handleRejectSubmission(w http.ResponseWriter, r *http.Request) {
	a.reviewSubmission(w, r, false)
}

// submissionStateParam 解析 ?state=，只接受 1/2/3，默认待审核。
func submissionStateParam(raw string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		if n == SubmissionApproved || n == SubmissionRejected {
			return n
		}
	}
	return SubmissionPending
}

// shortTime 把库里的时间转成「01-02 15:04」用于列表展示。
func shortTime(v any) string {
	t := scanTime(v)
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("01-02 15:04")
}
