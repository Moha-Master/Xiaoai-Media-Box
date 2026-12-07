package player

import (
	"errors"
	"fmt"
	"testing"
)

func TestErrorClassOf(t *testing.T) {
	base := errors.New("boom")
	if got := ClassOf(base); got != ErrCommand {
		t.Fatalf("未分类错误应按 ErrCommand 处理，得到 %v", got)
	}
	for _, class := range []ErrorClass{ErrTransport, ErrAuth, ErrNoData, ErrCommand} {
		err := Wrap(class, base)
		if got := ClassOf(err); got != class {
			t.Fatalf("ClassOf(%v)=%v", class, got)
		}
		if !errors.Is(err, base) {
			t.Fatalf("%v 应保留底层错误链", class)
		}
		if err.Error() != "boom" {
			t.Fatalf("Error() 不该改文本，得到 %q", err.Error())
		}
	}
	// 重复包裹不叠加
	once := Wrap(ErrTransport, base)
	twice := Wrap(ErrAuth, once)
	if ClassOf(twice) != ErrTransport {
		t.Fatalf("已分类的错误不该被重新分类，得到 %v", ClassOf(twice))
	}
	if Wrap(ErrTransport, nil) != nil {
		t.Fatal("Wrap(nil) 应返回 nil")
	}
}

func TestParseStatusClassifiesNoData(t *testing.T) {
	// 空输出/没有 JSON：链路可能通，但没有可用状态 → ErrNoData（不判离线）
	for _, raw := range [][]byte{nil, {}, []byte("ROM Type:release\n"), []byte(`{"code":0}`)} {
		_, err := ParseStatus(raw)
		if err == nil {
			// {"code":0} 是合法的"没有播放"回复，不算错误
			continue
		}
		if ClassOf(err) != ErrNoData {
			t.Fatalf("raw=%q 应归到 ErrNoData，得到 %v（%v）", raw, ClassOf(err), err)
		}
	}
	// 正常回复必须解析成功
	st, err := ParseStatus([]byte(`{"code":0,"info":"{ \"status\": 1, \"volume\": 20, \"play_song_detail\": { \"audio_id\": \"123\", \"position\": 5000, \"duration\": 200000 } }"}`))
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != 1 || st.TrackID() != 123 || st.Position != 5000 {
		t.Fatalf("解析结果不对：%+v", st)
	}
}

func TestClassifySSHErr(t *testing.T) {
	if got := ClassOf(classifySSHErr(fmt.Errorf("SSH 握手失败：ssh: unable to authenticate, attempted methods [none], no supported methods remain"))); got != ErrAuth {
		t.Fatalf("认证失败应归到 ErrAuth，得到 %v", got)
	}
	if got := ClassOf(classifySSHErr(fmt.Errorf("连接 1.2.3.4:22 失败：dial tcp: i/o timeout"))); got != ErrTransport {
		t.Fatalf("拨号失败应归到 ErrTransport，得到 %v", got)
	}
}
