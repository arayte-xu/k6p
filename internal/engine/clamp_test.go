package engine

import "testing"

func TestClampShards(t *testing.T) {
	cases := []struct{ want, vus, max, got int }{
		{4, 8, 4, 4},    // 正常：4 VU 以上给 4 片
		{4, 2, 8, 2},    // 2 个 VU 拆不出 4 片，降到 2 —— 真实踩过的那次
		{4, 1, 8, 1},    // 1 个 VU 只能 1 片
		{16, 100, 8, 8}, // 平台上限优先
		{0, 100, 4, 1},  // 不填分片数按 1
		{-3, 0, 0, 1},   // 计划不明时也别算出 0 片
	}
	for _, c := range cases {
		if got := clampShards(c.want, c.vus, c.max); got != c.got {
			t.Errorf("clampShards(%d, %d, %d) = %d, want %d", c.want, c.vus, c.max, got, c.got)
		}
	}
}
