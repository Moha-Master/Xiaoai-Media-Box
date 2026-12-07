package app

import (
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

func newPollSession(steady, burst time.Duration, rounds int) *Session {
	s := &Session{
		speaker:  config.SpeakerConfig{ID: "t", Name: "t", StatusPoll: 60},
		wakePoll: make(chan struct{}, 1),
		q:        queue.NewQueue(queue.LoopList),
	}
	s.pol = pollPolicy{steady: steady, burst: burst, rounds: rounds, drift: 4 * time.Second}
	return s
}

func TestPolicyDefaults(t *testing.T) {
	ssh := policyFromConfig(config.SpeakerConfig{Control: "ssh", StatusPoll: 15})
	if ssh.burst != 5*time.Second || ssh.rounds != 3 || ssh.drift != 4*time.Second {
		t.Fatalf("ssh 默认值不对：%+v", ssh)
	}
	cloud := policyFromConfig(config.SpeakerConfig{Control: "cloud", StatusPoll: 60})
	if cloud.drift != 8*time.Second {
		t.Fatalf("cloud 的偏差阈值应放宽到 8s（MiNA 起播延迟大），得到 %v", cloud.drift)
	}
	// 加密间隔比稳态还长 → 没有意义，压平
	p2 := policyFromConfig(config.SpeakerConfig{StatusPoll: 3, PollBurst: 30, PollRounds: 5})
	if p2.burst != 3*time.Second {
		t.Fatalf("burst 应被压到 steady，得到 %v", p2.burst)
	}
}

func TestBurstThenSteady(t *testing.T) {
	s := newPollSession(60*time.Second, 5*time.Second, 3)
	s.markUnstable("测试操作")
	for i, want := range []time.Duration{5 * time.Second, 5 * time.Second, 5 * time.Second, 60 * time.Second} {
		if got := s.consumeDelay(); got != want {
			t.Fatalf("第 %d 次应等 %v，得到 %v", i+1, want, got)
		}
	}
	if d := s.pollDebug()["mode"]; d != "steady" {
		t.Fatalf("额度用完后应回稳态，得到 %v", d)
	}
}

func TestBurstDoesNotStack(t *testing.T) {
	s := newPollSession(60*time.Second, 5*time.Second, 3)
	for i := 0; i < 10; i++ {
		s.markUnstable("连续操作")
	}
	if left := s.poll.left; left != 3 {
		t.Fatalf("重复触发应锁定在 3 轮，得到 %d", left)
	}
}

// 传输类失败：立即进入 burst，连续 3 次判离线；成功一次立即解除。
func TestProbeTransportFailureGoesOffline(t *testing.T) {
	s := newPollSession(60*time.Second, 5*time.Second, 3)
	trans := player.Wrap(player.ErrTransport, errFake)
	s.noteProbeResult(trans)
	if s.poll.left != 3 {
		t.Fatalf("传输失败应把回读切到 burst，得到 %d", s.poll.left)
	}
	if s.unreachable.Load() {
		t.Fatal("第一次失败不该判离线")
	}
	s.noteProbeResult(trans)
	if s.unreachable.Load() {
		t.Fatal("第二次失败还不该判离线")
	}
	s.noteProbeResult(trans)
	if !s.unreachable.Load() {
		t.Fatal("连续 3 次传输失败应判离线")
	}
	if s.q.View(0).Playing {
		t.Fatal("离线期间对外视图不应报告在播")
	}
	s.noteProbeResult(nil)
	if s.unreachable.Load() {
		t.Fatal("探测成功应立即解除冻结")
	}
	if streak, _ := s.failStreakNow(); streak != 0 {
		t.Fatalf("成功后计数应清零，得到 %d", streak)
	}
}

// 空状态/鉴权失败不能判离线；命令类的探测失败（云端常见 code=101）要计数。
func TestProbeErrorClasses(t *testing.T) {
	for _, class := range []player.ErrorClass{player.ErrNoData, player.ErrAuth} {
		s := newPollSession(60*time.Second, 5*time.Second, 3)
		for i := 0; i < 5; i++ {
			s.noteProbeResult(player.Wrap(class, errFake))
		}
		if s.unreachable.Load() {
			t.Fatalf("%v 不该被判成离线", class)
		}
		if streak, _ := s.failStreakNow(); streak != 0 {
			t.Fatalf("%v 不该计入失败次数，得到 %d", class, streak)
		}
	}
	// 命令类（例如 MiNA code=101「ubus server or device returned invalid result」）
	// 连续失败同样说明"拿不到状态"，按离线处理。
	s := newPollSession(60*time.Second, 5*time.Second, 3)
	for i := 0; i < 3; i++ {
		s.noteProbeResult(player.Wrap(player.ErrCommand, errFake))
	}
	if !s.unreachable.Load() {
		t.Fatal("连续 3 次命令类探测失败应判离线（云端离线就是这个形状）")
	}
}

// 操作失败也触发探测；传输失败立即计一次（一锤子买卖，不重发）。
func TestOpTransportFailureCountsImmediately(t *testing.T) {
	s := newPollSession(60*time.Second, 5*time.Second, 3)
	s.noteOpFailure(player.Wrap(player.ErrTransport, errFake))
	if streak, _ := s.failStreakNow(); streak != 1 {
		t.Fatalf("传输失败应立即计 1 次，得到 %d", streak)
	}
	if s.poll.left != 3 {
		t.Fatalf("操作失败应进入 burst，得到 %d", s.poll.left)
	}
	s.noteOpFailure(player.Wrap(player.ErrCommand, errFake))
	if streak, _ := s.failStreakNow(); streak != 1 {
		t.Fatalf("业务错误不该计数，得到 %d", streak)
	}
}

var errFake = &fakeErr{}

type fakeErr struct{}

func (*fakeErr) Error() string { return "boom" }
