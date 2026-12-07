package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAlarmPollDelayBackoff(t *testing.T) {
	cases := []struct {
		streak int
		want   time.Duration
	}{
		{-1, 60 * time.Second},
		{0, 60 * time.Second},
		{1, 120 * time.Second},
		{2, 240 * time.Second},
		{3, 300 * time.Second},
		{9, 300 * time.Second},
	}
	for _, c := range cases {
		if got := alarmPollDelay(c.streak); got != c.want {
			t.Errorf("alarmPollDelay(%d) = %v, want %v", c.streak, got, c.want)
		}
	}
}

// fakeAlarm 只实现 AlarmVolumeController，验证失败计数不影响缓存权威。
type fakeAlarm struct {
	vol int
	err error
}

func (f *fakeAlarm) AlarmVolume(context.Context) (int, error) { return f.vol, f.err }
func (f *fakeAlarm) SetAlarmVolume(_ context.Context, v int) error {
	f.vol = v
	return nil
}

func TestAlarmReadBackoffStreak(t *testing.T) {
	a := &fakeAlarm{err: errors.New("code=101")}
	s := &Session{alarm: a}
	for i := 1; i <= 2; i++ {
		if _, err := s.GetAlarmVolume(context.Background()); err == nil {
			t.Fatalf("read %d: expected error", i)
		}
		if got := s.alarmFailCount(); got != i {
			t.Fatalf("streak after failure %d = %d, want %d", i, got, i)
		}
	}
	if v, known := s.AlarmVolumeState(); known || v != 0 {
		t.Fatalf("failure changed cache: vol=%d known=%v", v, known)
	}

	// 一次成功立刻清零，缓存按原路径更新。
	a.err, a.vol = nil, 25
	if v, err := s.GetAlarmVolume(context.Background()); err != nil || v != 25 {
		t.Fatalf("recovered read = %d, %v", v, err)
	}
	if got := s.alarmFailCount(); got != 0 {
		t.Fatalf("streak after recovery = %d, want 0", got)
	}
	if v, known := s.AlarmVolumeState(); !known || v != 25 {
		t.Fatalf("cache after recovery: vol=%d known=%v", v, known)
	}
}

func TestAlarmSetClearsBackoffStreak(t *testing.T) {
	a := &fakeAlarm{err: errors.New("code=101")}
	s := &Session{alarm: a}
	_, _ = s.GetAlarmVolume(context.Background())
	if got := s.alarmFailCount(); got != 1 {
		t.Fatalf("streak = %d, want 1", got)
	}
	if err := s.SetAlarmVolume(context.Background(), 40); err != nil {
		t.Fatal(err)
	}
	if got := s.alarmFailCount(); got != 0 {
		t.Fatalf("streak after set = %d, want 0", got)
	}
	if v, known := s.AlarmVolumeState(); !known || v != 40 {
		t.Fatalf("cache after set: vol=%d known=%v", v, known)
	}
}
