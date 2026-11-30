package tokenizer

import (
	"strings"
	"testing"
)

func TestCJKTokenizeAndQuery(t *testing.T) {
	idx := TokenizeForIndex("成员甲在2025年3月提到５万元的报销合同，B市高新区，dwd_pay_callback_log表，BMSStack与PCSDevice，司马青衫")
	mustContain := []string{
		"成员", "员甲", "报销", "合同", "5", "5万", "万元", "b", "b市", "市高", "高新", "新区",
		"dwd_pay_callback_log", "callback", "bmsstack", "bms", "stack", "pcsdevice", "pcs", "device",
		"司马", "马青", "青衫",
	}
	for _, want := range mustContain {
		if !strings.Contains(" "+idx+" ", " "+want+" ") {
			t.Errorf("expected index tokens %q to contain %q", idx, want)
		}
	}

	q := BuildFTSQuery("B市 5万 OR 司马青衫")
	if !strings.Contains(q, `"b市"`) || !strings.Contains(q, `"5万"`) || !strings.Contains(q, "OR") || !strings.Contains(q, `"司马"`) {
		t.Errorf("unexpected FTS query: %s", q)
	}

	// Default ASCII >= 3 expands to ("mpp" OR "mpp"*); exact disables auto expansion; explicit * always preserved
	qMPP := BuildFTSQuery("MPP")
	if qMPP != `("mpp" OR "mpp"*)` {
		t.Errorf("expected default MPP prefix expansion, got: %s", qMPP)
	}
	qExact := BuildFTSQueryWithOptions("MPP", true)
	if qExact != `"mpp"` {
		t.Errorf("expected exact MPP query, got: %s", qExact)
	}
	qWild := BuildFTSQueryWithOptions("mpp*", true)
	if qWild != `"mpp"*` {
		t.Errorf("expected explicit wildcard preserved, got: %s", qWild)
	}
}
