package store

import (
	"context"
	"testing"
	"time"
)

func TestScheduleCRUDAndDue(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	next := time.Now().Add(time.Hour).UTC()
	sch := &Schedule{
		ScenarioID: "scn_x",
		Cron:       "0 9 * * *",
		Shards:     2,
		Enabled:    true,
		NextRunAt:  &next,
	}
	if err := s.CreateSchedule(ctx, sch); err != nil {
		t.Fatalf("create: %v", err)
	}
	if sch.ID == "" {
		t.Fatal("应该生成 ID")
	}

	// 未到点：不该被捞出来。
	due, err := s.DueSchedules(ctx, time.Now())
	if err != nil {
		t.Fatalf("due: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("还不该触发，得到 %d 条", len(due))
	}

	// 到点：捞出来。
	due, _ = s.DueSchedules(ctx, next.Add(time.Minute))
	if len(due) != 1 || due[0].ID != sch.ID {
		t.Fatalf("到点未触发: %+v", due)
	}

	// 停用之后到点也不触发。
	sch.Enabled = false
	if err := s.UpdateSchedule(ctx, sch); err != nil {
		t.Fatalf("update: %v", err)
	}
	if due, _ = s.DueSchedules(ctx, next.Add(time.Hour)); len(due) != 0 {
		t.Fatalf("停用的规则被触发了")
	}

	// 记一次「刚跑过」并推后。
	ranAt := time.Now().UTC()
	nextNext := ranAt.Add(24 * time.Hour)
	if err := s.MarkScheduleRan(ctx, sch.ID, ranAt, nextNext); err != nil {
		t.Fatalf("mark: %v", err)
	}
	got, err := s.GetSchedule(ctx, sch.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.LastRunAt == nil || got.NextRunAt == nil || !got.NextRunAt.Equal(nextNext) {
		t.Fatalf("时间没写对: last=%v next=%v", got.LastRunAt, got.NextRunAt)
	}

	if err := s.DeleteSchedule(ctx, sch.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetSchedule(ctx, sch.ID); err == nil {
		t.Fatal("删完还能读到")
	}
}
