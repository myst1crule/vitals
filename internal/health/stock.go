package health

import (
	_ "embed"

	"gopkg.in/yaml.v3"
)

//go:embed stock.yaml
var stockYAML []byte

// StockDefs returns the built-in alert definitions.
func StockDefs() []*Def {
	var defs []*Def
	if err := yaml.Unmarshal(stockYAML, &defs); err != nil {
		panic("stock alerts: " + err.Error())
	}
	for _, d := range defs {
		d.Source = "stock"
	}
	return defs
}
