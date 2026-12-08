package sqlcore

import "testing"

func TestLexNumberExponent(t *testing.T) {
	// 驱动（pymysql）把 float 参数写成 1.5e0，指数形式必须被识别成单个数字字面量。
	for _, tc := range []struct{ src, want string }{
		{"1.5e0", "1.5e0"}, {"1e3", "1e3"}, {"2.5E-2", "2.5E-2"}, {"1.5", "1.5"},
	} {
		toks, err := Lex("INSERT INTO t VALUES (" + tc.src + ")")
		if err != nil {
			t.Fatalf("%s: lex: %v", tc.src, err)
		}
		var nums []string
		for _, tk := range toks {
			if tk.Kind == TokNumber {
				nums = append(nums, tk.Text)
			}
		}
		if len(nums) != 1 || nums[0] != tc.want {
			t.Fatalf("%s: got %v want [%s]", tc.src, nums, tc.want)
		}
		if f, err := ParseNumber(tc.want); err != nil || f <= 0 {
			t.Fatalf("%s: ParseNumber %v %v", tc.want, f, err)
		}
	}
	// 1e 后面不是数字时不能吞掉 e：应当是数字 1 + 标识符 e
	toks, err := Lex("SELECT 1e")
	if err != nil {
		t.Fatalf("SELECT 1e: %v", err)
	}
	if toks[1].Kind != TokNumber || toks[1].Text != "1" || toks[2].Kind != TokIdent || toks[2].Text != "e" {
		t.Fatalf("SELECT 1e: unexpected tokens %+v", toks)
	}
}
