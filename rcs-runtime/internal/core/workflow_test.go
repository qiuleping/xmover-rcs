package core

// §4.1 可维护性拆分单测：CommitWorkflowStep 的提交前校验与编码（workflowCommitPayload）
// 为纯函数，可独立验证输入校验与幂等比较用的规范化 JSON 输出。

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestWorkflowCommitPayloadValidation 校验缺步骤/缺工作流被拒绝。
func TestWorkflowCommitPayloadValidation(t *testing.T) {
	// 缺步骤键。
	if _, _, _, err := workflowCommitPayload(&WorkflowStepCommit{
		TaskID: "T-1", Workflow: &rcsv1.WorkflowRef{WorkflowId: "w1"},
		Reply: &rcsv1.EvaluateNextStepReply{Step: &rcsv1.StepKey{Key: ""}},
	}); err == nil {
		t.Fatal("缺步骤键应拒绝")
	}
	// 缺工作流。
	if _, _, _, err := workflowCommitPayload(&WorkflowStepCommit{
		TaskID: "T-1",
		Reply:  &rcsv1.EvaluateNextStepReply{Step: &rcsv1.StepKey{Key: "load-1"}},
	}); err == nil {
		t.Fatal("缺工作流应拒绝")
	}
}

// TestWorkflowCommitPayloadEncoding 编码意图/检查点/事件为规范化 JSON。
func TestWorkflowCommitPayloadEncoding(t *testing.T) {
	params, _ := structpb.NewStruct(map[string]any{"station": "P-01", "layer": 1})
	in := &WorkflowStepCommit{
		TaskID: "T-1",
		Workflow: &rcsv1.WorkflowRef{
			WorkflowId: "builtin.load-wait-unload", WorkflowRevision: "r1", RuntimeAbi: "rcs.lua.v1",
		},
		ConfirmedEvents: []*rcsv1.WorkflowEvent{{
			EventId: "ev-1", EventType: "task.assigned", SubjectId: "V-1",
		}},
		Reply: &rcsv1.EvaluateNextStepReply{
			Step: &rcsv1.StepKey{Key: "load-1", Iteration: 1},
			Intent: &rcsv1.EvaluateNextStepReply_Action{Action: &rcsv1.WorkflowActionIntent{
				ActionType: "robot.load", TargetResourceId: "P-01", Parameters: params,
			}},
			NextCheckpoint: mustStruct(map[string]any{"index": 1}),
		},
	}
	intentJSON, cpJSON, evJSON, err := workflowCommitPayload(in)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	if string(intentJSON) == "" || string(cpJSON) == "" || string(evJSON) == "" {
		t.Fatal("编码输出不应为空")
	}
	// 事件编码含 eventId/eventType/subjectId。
	if !strings.Contains(string(evJSON), "ev-1") || !strings.Contains(string(evJSON), "task.assigned") {
		t.Errorf("事件编码缺失关键字段: %s", evJSON)
	}
	// 动作意图含 actionType 与 targetResourceId（幂等比较基线）。
	if !strings.Contains(string(intentJSON), "robot.load") || !strings.Contains(string(intentJSON), "P-01") {
		t.Errorf("意图编码缺失动作字段: %s", intentJSON)
	}
}

// mustStruct 构造 Struct（测试用，编码失败即 panic）。
func mustStruct(m map[string]any) *structpb.Struct {
	s, err := structpb.NewStruct(m)
	if err != nil {
		panic(err)
	}
	return s
}
