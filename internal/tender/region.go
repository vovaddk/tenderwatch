package tender

import "strings"

// RegionNames are the canonical region names in display order.
var RegionNames = []string{
	"Вінницька", "Волинська", "Дніпропетровська", "Донецька", "Житомирська", "Закарпатська",
	"Запорізька", "Івано-Франківська", "Київ", "Київська", "Кіровоградська", "Крим", "Луганська",
	"Львівська", "Миколаївська", "Одеська", "Полтавська", "Рівненська", "Севастополь", "Сумська",
	"Тернопільська", "Харківська", "Херсонська", "Хмельницька", "Черкаська", "Чернівецька", "Чернігівська",
}

// Region turns the free text of an address into one of RegionNames, or "" when
// it is not recognised. The city of Kyiv and Kyiv region are different regions.
func Region(raw string) string {
	s := strings.ToLower(strings.Join(strings.Fields(raw), " "))
	switch {
	case s == "":
		return ""
	case strings.Contains(s, "крим"):
		return "Крим"
	case strings.Contains(s, "севастополь"):
		return "Севастополь"
	case strings.Contains(s, "київськ"):
		return "Київська"
	case strings.Contains(s, "київ"):
		return "Київ"
	}
	for _, name := range RegionNames {
		if strings.Contains(s, strings.TrimSuffix(strings.ToLower(name), "а")) {
			return name
		}
	}
	return ""
}
