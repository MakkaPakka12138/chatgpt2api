package service

import (
	"context"
	"errors"
	"testing"
)

// 上游 4 张里出了 3 张、1 张失败：任务按成功返回已出的 3 张，不能整批作废。
func TestImageAPITaskRunReturnsPartialResults(t *testing.T) {
	_, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	identity := Identity{ID: "key-1"}
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "job-1", Request: ImageRequest{Prompt: "cat", Count: 4}})
	key := taskKey("key-1", "job-1")
	input, err := tasks.readInput(key)
	if err != nil {
		t.Fatal(err)
	}
	tasks.images = func(_ context.Context, request ImageRequest, _ *CallLog) ([]ImageResult, error) {
		if !request.AllowPartial || request.Count != 4 {
			t.Fatalf("task request = %+v", request)
		}
		return []ImageResult{{URL: "/a.png"}, {URL: "/c.png"}, {URL: "/d.png"}}, errors.New("unexpected EOF")
	}
	tasks.active[key] = true
	tasks.run(key, identity, "edit", input)
	item := tasks.List(ctx, identity, []string{"job-1"})["items"].([]map[string]any)[0]
	data, _ := item["data"].([]map[string]any)
	if item["status"] != taskSuccess || len(data) != 3 || data[1]["url"] != "/c.png" || item["partial"] != true {
		t.Fatalf("partial results should be delivered: %v", item)
	}
}

// 调用方在生成中途取消：上游已出的图片仍按成功返回；一张没出才是取消/失败。
func TestImageAPITaskRunKeepsResultsAfterCancel(t *testing.T) {
	_, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	identity := Identity{ID: "key-1"}
	for _, id := range []string{"done", "empty"} {
		tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: id, Request: ImageRequest{Prompt: id, Count: 2}})
	}
	run := func(id string, results []ImageResult, err error) map[string]any {
		key := taskKey("key-1", id)
		input, readErr := tasks.readInput(key)
		if readErr != nil {
			t.Fatal(readErr)
		}
		tasks.active[key] = true
		tasks.update(key, map[string]any{"status": taskRunning})
		if cancelled, cancelErr := tasks.Cancel(identity, id); cancelErr != nil || cancelled["phase"] != "cancelling" {
			t.Fatalf("cancel running task = %v, %v", cancelled, cancelErr)
		}
		tasks.images = func(context.Context, ImageRequest, *CallLog) ([]ImageResult, error) { return results, err }
		tasks.run(key, identity, "generate", input)
		return tasks.List(ctx, identity, []string{id})["items"].([]map[string]any)[0]
	}
	item := run("done", []ImageResult{{URL: "/a.png"}, {URL: "/b.png"}}, nil)
	if data, _ := item["data"].([]map[string]any); item["status"] != taskSuccess || len(data) != 2 {
		t.Fatalf("finished images must survive the cancel request: %v", item)
	}
	item = run("empty", nil, errors.New("ChatGPT 生图超时"))
	if item["status"] != taskError || item["error"] != "ChatGPT 生图超时" {
		t.Fatalf("cancelled task without images should fail: %v", item)
	}
}

func TestPartialImageResultsKeepsOrder(t *testing.T) {
	results := []ImageResult{{URL: "/0"}, {}, {URL: "/2"}, {URL: "/3"}}
	partial := partialImageResults(results, []bool{true, false, true, true})
	if len(partial) != 3 || partial[0].URL != "/0" || partial[1].URL != "/2" || partial[2].URL != "/3" {
		t.Fatalf("partial = %+v", partial)
	}
}
