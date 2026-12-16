package config

type Observability struct {
	Service  string `json:"service"`
	Host     string `json:"host"`
	Public   string `json:"public"`
	Secret   string `json:"secret"`
	Insecure bool   `json:"insecure"`
	Enabled  bool   `json:"enabled"`
}
