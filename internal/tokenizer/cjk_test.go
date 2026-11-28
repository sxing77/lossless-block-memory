package tokenizer

import (
	"strings"
	"testing"
)

func TestCJKTokenizeAndQuery(t *testing.T) {
	idx := TokenizeForIndex("成员甲在2025年3月提到５万元的报销合同，B市高新区，dwd_pay_callback_log表，司马青衫")
	mustContain := []string{"成员", "员甲", "报销", "合同", "5", "5万", "万元", "b", "b市", "市高", "高新", "新区", "dwd_pay_callback_log", "callback", "司马", "马青", "青衫"}
	for _, want := range mustContain {
		if !strings.Contains(" "+idx+" ", " "+want+" ") {
			t.Errorf("expected index tokens %q to contain %q", idx, want)
		}
	}

	q := BuildFTSQuery("B市 5万 OR 司马青衫")
	if !strings.Contains(q, `"b市"`) || !strings.Contains(q, `"5万"`) || !strings.Contains(q, "OR") || !strings.Contains(q, `"司马"`) {
		t.Errorf("unexpected FTS query: %s", q)
	}
}
