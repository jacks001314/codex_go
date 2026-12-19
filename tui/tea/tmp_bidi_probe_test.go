package tea

import (
  "fmt"
  "testing"
  "golang.org/x/text/unicode/bidi"
)
func TestTmpBidiProbe(t *testing.T){
  for _, s := range []string{"اللون: aaaa أخضر", "1. «غيّر اللون إلى aaaa. حافظ على النص»", "aaabccc"} {
    var p bidi.Paragraph
    _, err := p.SetString(s)
    o, err2 := p.Order()
    fmt.Printf("SRC %q dir=%v err=%v %v\n", s, p.Direction(), err, err2)
    for i:=0;i<o.NumRuns();i++ { r:=o.Run(i); a,b:=r.Pos(); fmt.Printf("run %d %v %q [%d:%d]\n",i,r.Direction(),r.String(),a,b) }
  }
}
