package management

import (
	"database/sql"
	"encoding/csv"
	"net/http"
	"strconv"
	"time"
)

var skillActivityKinds = []string{
	skillView, skillDetail, exampleCopied, installRequested, installVerified, updateRequested, updateVerified,
	rollbackVerified, hostDiscovered, samplePassed, feedbackSubmitted,
}
var skillFeedbackKinds = []string{"useful", "guide", "output", "permission"}

type skillStatistic struct {
	Skill    string           `json:"skill_id"`
	Name     string           `json:"display_name"`
	Counts   map[string]int64 `json:"counts"`
	Feedback map[string]int64 `json:"feedback"`
}

type statsWindow struct {
	Start, End time.Time
	Days       int
}

const visiblePublishedStatSkill = `s.tenant=$1 AND s.archived=0 AND ` + publishedSkillExists

const publishedSkillExists = `EXISTS(SELECT 1 FROM skill_versions v WHERE v.skill=s.id AND v.state='published')`

func parseStatsWindow(r *http.Request) (statsWindow, error) {
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		if raw != "7" && raw != "30" && raw != "90" {
			return statsWindow{}, invalid
		}
		days, _ = strconv.Atoi(raw)
	}
	end := skillActivityDay(time.Now()).AddDate(0, 0, 1)
	return statsWindow{Start: end.AddDate(0, 0, -days), End: end, Days: days}, nil
}

func (s *Server) readSkillStatistics(r *http.Request, i Identity, window statsWindow, noLimit bool) ([]skillStatistic, *string, error) {
	limit, cursor := 20, r.URL.Query().Get("cursor")
	if noLimit {
		limit, cursor = 1<<31-2, ""
	} else if value := r.URL.Query().Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 100 {
			return nil, nil, invalid
		}
		limit = n
	}
	scope := visiblePublishedStatSkill + " AND " + visibleDepartment(2)
	var name string
	if cursor != "" {
		if !validUUID(cursor) {
			return nil, nil, invalid
		}
		err := s.DB.QueryRowContext(r.Context(), "SELECT s.name FROM skills s WHERE "+scope+" AND s.id=$3", i.Tenant, i.Department, cursor).Scan(&name)
		if err != nil {
			return nil, nil, err
		}
	}
	rows, err := s.DB.QueryContext(r.Context(), `WITH visible AS (
		SELECT s.id,s.name FROM skills s WHERE `+scope+`
		AND ($3='' OR s.name>$4 OR (s.name=$4 AND s.id>$3))
		ORDER BY s.name,s.id LIMIT $5
	)
	SELECT v.id,v.name,COALESCE(e.kind,''),COALESCE(e.feedback,''),COUNT(e.kind)
		FROM visible v LEFT JOIN skill_activity e ON e.tenant=$1 AND e.skill=v.id AND e.occurred>=$6 AND e.occurred<$7
		GROUP BY v.id,v.name,e.kind,e.feedback ORDER BY v.name,v.id`,
		i.Tenant, i.Department, cursor, name, limit+1, window.Start.Unix(), window.End.Unix())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items, next, err := readSkillStatisticRows(rows, limit)
	return items, next, err
}

func readSkillStatisticRows(rows *sql.Rows, limit int) ([]skillStatistic, *string, error) {
	items := []skillStatistic{}
	for rows.Next() {
		var id, name, kind, feedback string
		var count int64
		if err := rows.Scan(&id, &name, &kind, &feedback, &count); err != nil {
			return nil, nil, err
		}
		if len(items) == 0 || items[len(items)-1].Skill != id {
			if len(items) == limit {
				return items, &items[len(items)-1].Skill, nil
			}
			items = append(items, skillStatistic{Skill: id, Name: name, Counts: make(map[string]int64), Feedback: make(map[string]int64)})
		}
		entry := &items[len(items)-1]
		if kind != "" {
			entry.Counts[kind] += count
		}
		if kind == feedbackSubmitted && feedback != "" {
			entry.Feedback[feedback] += count
		}
	}
	return items, nil, rows.Err()
}

func (s *Server) skillStatistics(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	window, err := parseStatsWindow(r)
	if err != nil {
		return err
	}
	items, next, err := s.readSkillStatistics(r, i, window, false)
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": next,
		"start_at": at(window.Start.Unix()), "end_at": at(window.End.Unix()), "days": window.Days})
	return nil
}

func (s *Server) exportSkillStatistics(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	window, err := parseStatsWindow(r)
	if err != nil {
		return err
	}
	items, _, err := s.readSkillStatistics(r, i, window, true)
	if err != nil {
		return err
	}
	var out exportBuffer
	_, _ = out.WriteString("\uFEFF")
	writer := csv.NewWriter(&out)
	headers := append([]string{"start_at", "end_at", "skill_id", "display_name"}, skillActivityKinds...)
	for _, label := range skillFeedbackKinds {
		headers = append(headers, "feedback_"+label)
	}
	if err = writer.Write(headers); err != nil {
		return err
	}
	for _, item := range items {
		row := []string{at(window.Start.Unix()), at(window.End.Unix()), item.Skill, exportCell("display_name", item.Name)}
		for _, kind := range skillActivityKinds {
			row = append(row, strconv.FormatInt(item.Counts[kind], 10))
		}
		for _, label := range skillFeedbackKinds {
			row = append(row, strconv.FormatInt(item.Feedback[label], 10))
		}
		if err = writer.Write(row); err != nil {
			return err
		}
	}
	writer.Flush()
	if err = writer.Error(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="yue-skill-activity.csv"`)
	_, err = w.Write(out.Bytes())
	return err
}
