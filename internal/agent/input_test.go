package agent_test

import (
	"strings"
	"testing"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

func TestParseAudioAndFile(t *testing.T) {
	t.Parallel()
	audio, err := agent.ParseAudio("UklGRg==", "wav")
	if err != nil || audio.URL() != "data:audio/wav;base64,UklGRg==" {
		t.Fatalf("ParseAudio: %+v %v", audio, err)
	}
	if _, err := agent.ParseAudio("UklGRg==", "exe"); err == nil {
		t.Fatal("accepted unsupported audio format")
	}
	if _, err := agent.ParseAudio("!!!", "wav"); err == nil {
		t.Fatal("accepted bad base64 audio")
	}
	audioURL, err := agent.ParseAudioURL("data:audio/mpeg;base64,UklGRg==")
	if err != nil || audioURL.MediaType != "audio/mpeg" {
		t.Fatalf("ParseAudioURL: %+v %v", audioURL, err)
	}
	if _, err := agent.ParseAudioURL("https://example.com/a.wav"); err == nil {
		t.Fatal("accepted remote audio url")
	}

	textFile, err := agent.ParseFile("notes.txt", "data:text/plain;base64,aGVsbG8=")
	if err != nil || textFile.Text != "hello" || !strings.Contains(textFile.FramedText(), `name="notes.txt"`) {
		t.Fatalf("ParseFile text: %+v %v", textFile, err)
	}
	pdfFile, err := agent.ParseFile("doc.pdf", "JVBERi0xLjAK")
	if err != nil || pdfFile.MediaType != "application/pdf" || pdfFile.Text != "" {
		t.Fatalf("ParseFile pdf: %+v %v", pdfFile, err)
	}
	if _, err := agent.ParseFile("bin.exe", "data:application/octet-stream;base64,AAAA"); err == nil {
		t.Fatal("accepted unsupported file media type")
	}
}
