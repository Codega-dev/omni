package main

import (
	"reflect"
	"sort"
	"testing"

	"example.com/omni/plugin"
)

func TestRegisteredHandlers(t *testing.T) {
	var got []string
	srv := &server{}
	voice := &voiceController{}
	registerHandlersWith(func(name string, _ plugin.HandleFunc) {
		got = append(got, name)
	}, srv, voice)
	sort.Strings(got)
	want := []string{
		"chat.conversation.create", "chat.conversation.stop", "chat.conversation.usage",
		"chat.conversations.import", "chat.conversations.pending",
		"chat.models", "chat.openai.completions",
		"chat.openai.completions.cancel", "chat.openai.completions.next",
		"chat.openai.models",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("handlers without voice = %v, want %v", got, want)
	}
	voice.mu.Lock()
	voice.state = voiceDownloading
	voice.mu.Unlock()
	got = nil
	registerHandlersWith(func(name string, _ plugin.HandleFunc) {
		got = append(got, name)
	}, srv, voice)
	sort.Strings(got)
	wantVoice := append(append([]string{}, want...), "transcribe")
	sort.Strings(wantVoice)
	if !reflect.DeepEqual(got, wantVoice) {
		t.Errorf("handlers with voice pending = %v, want %v", got, wantVoice)
	}
}
