package conversationprojection_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestHashAtomGoldenIdentities(t *testing.T) {
	atomCases := []struct {
		name string
		atom conversationprojection.MessageAtomV1
		want string
	}{
		{"role system", conversationprojection.MessageAtomV1{Role: aipapi.RoleSystem, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:b88b4df0ee70b8cbd5847db67e83d6a583fb6c7bd99180f57a5eda80af4927a2"},
		{"role developer", conversationprojection.MessageAtomV1{Role: aipapi.RoleDeveloper, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:110ace19ab6628f31df03bff3bd93aeaa59a331f24ed3868244eda6688fca78a"},
		{"role user", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:016f912f5bedd2c0f3f06ddb2fc6dd2e2ee8a7e9eb5127e2e5d2c692a506c3b3"},
		{"role assistant", conversationprojection.MessageAtomV1{Role: aipapi.RoleAssistant, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:d814ce022276a80791e5e0799ebcc7ea3366a8205c62e01a80acb855d8a76bcf"},
		{"role tool", conversationprojection.MessageAtomV1{Role: aipapi.RoleTool, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:19a4c4d2412b76288317bdc61f4110fc9cc23dcce8a97e6a22b1d3da197110ce"},
		{"role escapes", conversationprojection.MessageAtomV1{Role: aipapi.Role(`we"ird<>&`), Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:5656b83f6df617a937d9b662813d4a28e4c54fc6f4c1fe7e16f6ed015debb461"},
		{"role invalid utf8", conversationprojection.MessageAtomV1{Role: aipapi.Role("\xffbad"), Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:977c3bc1bbd045d179cf81a5ee59310e87d175b2811a681d514e1c401322b113"},
		{"role empty", conversationprojection.MessageAtomV1{Role: "", Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "x"}}}, "v1:dd5b6ddf45a21afbcb00e58e3df8ae96f9d668070498abaac02f6696aca1f6f2"},
		{"content nil", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser}, "v1:1f4fcba7da3966a98f8a2a50259a7a153844d32305f7e6759747794e29666cef"},
		{"content empty", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{}}, "v1:b9a243a79e1b0a30992de0acf9358b25bebbff349f7f7376c3fe43841cd827eb"},
		{"text escapes", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindText, Text: "a<b>&\"\\\n\t\r\x00\xff\u2028\u2029😀"}}}, "v1:38f14090f46702d5a16bb47664ad90d8f34943668d94c7404feb4f56aa64aca5"},
		{"image ref", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindImageRef, ImageRef: "img", ImageMIME: "image/png"}}}, "v1:0bae83d010bd77c9d2e62fcda83133d1ae0e57ad693063a52a16b95f5daff9f8"},
		{"file ref", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindFileRef, FileRef: "f", FileData: "d<&", FileMIME: "text/plain", FileName: "n.txt"}}}, "v1:2520171a135ed4dbecbe8662a7f48d18551b761ddd2d614b6b54eb2c7c150537"},
		{"video ref", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindVideoRef, VideoRef: "v", VideoMIME: "video/mp4"}}}, "v1:460aab92ea95ad44750ea497b1bddec14bbddf711dc1dda515c4460a02076b2f"},
		{"refusal", conversationprojection.MessageAtomV1{Role: aipapi.RoleAssistant, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindRefusal, Refusal: "r<&", ChatRefusalContent: aipapi.ChatRefusalContentArray}}}, "v1:1b38a1077ba29f616dd9e563d8f981322d8303984fc3b4a24983001e3843c828"},
		{"reasoning full", conversationprojection.MessageAtomV1{Role: aipapi.RoleAssistant, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindReasoning, Reasoning: &conversationprojection.NormalizedReasoning{Dialect: "anthropic", Text: "t<&", Signature: "sig", Opaque: jsoncodec.RawMessage(`{"b":2,"a":"<&>"}`), Summary: jsoncodec.RawMessage(`[1,2]`), Content: jsoncodec.RawMessage(`{"z":null}`), EncryptedContent: jsoncodec.RawMessage(`"opaque"`), EncryptedContentPresent: true}}}}, "v1:b9875ca0497873868ec3298f16c82db207f489f2a2ae2526f52b1cd595851a96"},
		{"summary", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindSummary, Summary: "s<&\r\n"}}}, "v1:c6147d1bf42a363087eaac94fb551a1121c6d79029aaac60fa5329764af2aa81"},
		{"annotation kind", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindAnnotation, Annotation: &conversationprojection.NormalizedAnnotation{Type: "a", Data: jsoncodec.RawMessage(`{"z":1}`)}}}}, "v1:856c90d160634c45be5962c3460a0704b8bd43b6c25e24b7d9ef8deaf817d4d2"},
		{"assistant ref", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindAssistantRef, AssistantRef: "a1"}}}, "v1:a1efedc625caed97036b8d14cc27398cfe1cdb936ce1d80adce98b617c4a2345"},
		{"json kind spaced raw", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindJSON, Text: `{"k":1}`, JSON: jsoncodec.RawMessage(`{ "k" : [ 1, 2 ] }`), Annotation: &conversationprojection.NormalizedAnnotation{Type: "json_content", Data: jsoncodec.RawMessage(`{"k":[1,2]}`)}}}}, "v1:e6d1b4dee53f1a2112e6875bf77fc306fceb79f7f108a9cb808f421cc863aa27"},
		{"tool result", conversationprojection.MessageAtomV1{Role: aipapi.RoleTool, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindToolResult, Text: "out<&\r\n"}}}, "v1:2342a6edd94ee6406476f126e724f32f61acd30ecd74d0e5371ed621f55c0ea1"},
		{"extension", conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindExtension, Extension: &conversationprojection.NormalizedExtension{Namespace: "n", Type: "t", Implementor: "i", Data: jsoncodec.RawMessage(`{"q":"<&>"}`)}}}}, "v1:b788b4f22553fd20594ad725ba2e12dad30c9a22e4d532068f1d07cf1a78337f"},
		{"multi part", conversationprojection.MessageAtomV1{Role: aipapi.RoleAssistant, Content: []conversationprojection.NormalizedContent{
			{Kind: conversationprojection.ContentKindText, Text: "one"},
			{Kind: conversationprojection.ContentKindImageRef, ImageRef: "img"},
			{Kind: conversationprojection.ContentKindRefusal, Refusal: "no"},
		}}, "v1:ba1522df9007ad6063a5afe8d3f9ed67517015b4a69f9e2dcf4c1fbcffc9d12c"},
	}
	for _, tc := range atomCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := conversationprojection.HashAtom(tc.atom)
			if err != nil {
				t.Fatalf("HashAtom: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("identity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHashAtomGoldenBlobIdentities(t *testing.T) {
	blobOf := func(text string) *aipapi.ContentBlob {
		t.Helper()
		blob, err := aipapi.NewContentBlob(identityBlobSource{text: text, length: int64(len(text))})
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	cases := []struct {
		name string
		item aipapi.Item
		want string
	}{
		{"item text blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blobOf("blob <& \"text\" \r\n end")}}}, "v1:ac9b8dbd06105039e3a32e93ddd5c5644bac4f9266853df1dfa9363df97d4d8b"},
		{"item empty text blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blobOf("")}}}, "v1:735835bdf5bffab0d193e86c0f1215f0710f0951d3570ada8424346b3ae290a1"},
		{"item refusal blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, RefusalBlob: blobOf("refused <&")}}}, "v1:8dabf8aa4865b51c97dde3a733197e9464e1c994b28fe6e15ad64452910c6bfe"},
		{"item file data blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileDataBlob: blobOf("file\r\nbytes")}}}, "v1:d88f894005f4633226d4075e1ccc8de23173e86adfc5be7dc3d5c489c57b8b3a"},
		{"item json blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: blobOf(`{ "b" : 2, "a" : 1 }`)}}}, "v1:40d948e3e583f62b507ada68aa26957909fca09c81a06e5e4abaa54bf70328c1"},
		{"item tool result blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleTool, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartToolResult, TextBlob: blobOf("result <&")}}}, "v1:524241fbd495337c7ad18f2e9aff905794a57184d1429e42e773d6d9df42d01d"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := conversationprojection.ItemIdentityOf(tc.item)
			if err != nil {
				t.Fatalf("ItemIdentityOf: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("identity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHashAtomInvalidRawFails(t *testing.T) {
	atom := conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: []conversationprojection.NormalizedContent{{Kind: conversationprojection.ContentKindJSON, JSON: jsoncodec.RawMessage(`{"broken":`)}}}
	if _, err := conversationprojection.HashAtom(atom); err == nil {
		t.Fatal("HashAtom must fail on invalid raw JSON")
	}
	if _, err := conversationprojection.CanonicalAtomBytes(atom); err == nil {
		t.Fatal("CanonicalAtomBytes must fail on invalid raw JSON")
	}
}
