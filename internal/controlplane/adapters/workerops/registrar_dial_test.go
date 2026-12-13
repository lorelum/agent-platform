package workerops

import "testing"

func TestFormatDialAddr(t *testing.T) {
	if got := formatDialAddr("", "svc", "ns", 4600); got != "svc.ns.svc.cluster.local:4600" {
		t.Fatalf("默认模板不符: %s", got)
	}
	if got := formatDialAddr("{{service}}.{{namespace}}.cluster:{{port}}", "svc", "ns", 4600); got != "svc.ns.cluster:4600" {
		t.Fatalf("占位符模板不符: %s", got)
	}
	if got := formatDialAddr("10.0.0.1:4600", "svc", "ns", 4600); got != "10.0.0.1:4600" {
		t.Fatalf("字面地址应原样: %s", got)
	}
}
