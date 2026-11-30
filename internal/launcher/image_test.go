package launcher

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
)

func TestExpandImageTag(t *testing.T) {
	const ref = "registry.example.com/ai-flow/ai-flow-agent:${AI_FLOW_IMAGE_TAG}"
	for _, c := range []struct{ image, tag, want string }{
		{ref, "20261129-101500", "registry.example.com/ai-flow/ai-flow-agent:20261129-101500"},
		{ref, "", "registry.example.com/ai-flow/ai-flow-agent:v1"}, // falls back to the version
		{"registry.example.com/agent:3295049", "20261129-101500", "registry.example.com/agent:3295049"},
		{"agent:${HOME}", "x", "agent:${HOME}"}, // only this placeholder
	} {
		t.Setenv("AI_FLOW_IMAGE_TAG", c.tag)
		if got := expandImage(c.image, "v1"); got != c.want {
			t.Errorf("%s with tag %q: %s, want %s", c.image, c.tag, got, c.want)
		}
	}
}

func TestLaunchResolvesTheImageTag(t *testing.T) {
	t.Setenv("AI_FLOW_IMAGE_TAG", "20261129-101500")
	cs := fake.NewSimpleClientset()
	env := &config.Environment{Runs: config.Runs{Namespace: "runs", CPU: "1", Memory: "1Gi", CPURequest: "100m", MemoryRequest: "256Mi"}}
	k := NewKube(cs, env)
	name, err := k.Launch(context.Background(), engine.LaunchSpec{RunID: "r-1", Seq: 1, Node: "n", Type: "agent", Timeout: time.Minute,
		Image: "reg/agent:${AI_FLOW_IMAGE_TAG}"})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := cs.BatchV1().Jobs("runs").Get(context.Background(), name, metav1.GetOptions{})
	if got := job.Spec.Template.Spec.Containers[0].Image; got != "reg/agent:20261129-101500" {
		t.Fatal(got)
	}
}
