package llmwire

import "testing"

// HasImage is what validation checks against a model's vision capability, so it
// has to be exact: a text part that merely mentions an image is not one.
func TestMessage_HasImage(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  Message
		want bool
	}{
		{"plain text", User("a picture of a cat"), false},
		{
			"text parts only",
			Message{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "image_url"}}},
			false,
		},
		{
			"an image part",
			Message{Role: RoleUser, Parts: []Part{
				{Kind: PartText, Text: "what is this?"},
				{Kind: PartImage, URL: "data:image/png;base64,AAAA"},
			}},
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.msg.HasImage(); got != tc.want {
				t.Errorf("HasImage() = %v, want %v", got, tc.want)
			}
		})
	}
}
