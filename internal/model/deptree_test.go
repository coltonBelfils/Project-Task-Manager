package model

import (
	"encoding/json"
	"testing"
)

func TestRepeatedDepTreeNodeIsShort(t *testing.T) {
	root := &DepTreeNode{TaskRef: TaskRef{Key: "A-1", Title: "One", Status: StatusTodo}, Children: []*DepTreeNode{
		{TaskRef: TaskRef{ID: 7, Key: "A-2", Status: StatusDone}, Repeated: true}}}
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Title    string            `json:"title"`
		Children []json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Title != "One" || len(got.Children) != 1 || string(got.Children[0]) != `{"key":"A-2","status":"done","repeated":true}` {
		t.Fatalf("%s", raw)
	}
}
