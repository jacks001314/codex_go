package pets

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAmbientPetRotatesTmuxSlotsWithoutDeletingVisibleFrameLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.png")
	if err := os.WriteFile(path, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	request := AmbientPetDraw{
		Frame:    path,
		Protocol: ImageProtocolKitty,
		Columns:  2,
		Rows:     1,
	}
	base := uint32(0x800000)
	first := base + 253
	second := first + 1
	state := PetImageRenderState{}

	for index, wantID := range []uint32{first, second, first} {
		var output bytes.Buffer
		if err := RenderAmbientPetImage(&output, &state, &request, nil, PetImageOptions{PaneBase: &base}); err != nil {
			t.Fatalf("frame %d: %v", index, err)
		}
		text := output.String()
		if !strings.Contains(text, ",i="+uintToString(wantID)+",U=1,") {
			t.Errorf("frame %d did not transmit id %d: %q", index, wantID, text)
		}
		if index > 0 {
			visible := []uint32{first, second}[index-1]
			if strings.Contains(text, ",d=I,i="+uintToString(visible)+",") {
				t.Errorf("frame %d deleted visible id %d before replacement: %q", index, visible, text)
			}
		}
	}

	var clear bytes.Buffer
	if err := RenderAmbientPetImage(&clear, &state, nil, nil, PetImageOptions{PaneBase: &base}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint32{first, second} {
		if !strings.Contains(clear.String(), ",d=I,i="+uintToString(id)+",") {
			t.Errorf("clear did not delete ambient id %d: %q", id, clear.String())
		}
	}
}

func TestDirectKittyAmbientPetKeepsSingleImageIDLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.png")
	if err := os.WriteFile(path, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	request := AmbientPetDraw{Frame: path, Protocol: ImageProtocolKitty, Columns: 2, Rows: 1}
	state := PetImageRenderState{}
	for index := 0; index < 3; index++ {
		var output bytes.Buffer
		if err := RenderAmbientPetImage(&output, &state, &request, nil, PetImageOptions{}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), ",i="+uintToString(AmbientPetImageID)+",") {
			t.Fatalf("direct frame %d changed ambient id: %q", index, output.String())
		}
	}
}
