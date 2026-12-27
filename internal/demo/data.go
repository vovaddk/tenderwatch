package demo

import (
	"fmt"
	"time"
)

// Everything here is invented: buyers, their codes, tenders and sums.

type sample struct {
	title  string
	buyer  int
	cpv    string
	cpvs   string
	items  []string
	sum    float64
	closes time.Duration // from the start of the demo
	method string
	about  string
}

var buyers = []struct{ name, code, region string }{
	{"Комунальне підприємство «Вигаданська міська лікарня»", "90000001", "Львівська область"},
	{"Департамент освіти Придуманої міської ради", "90000002", "Полтавська область"},
	{"Ліцей № 100 міста Небувалого", "90000003", "Черкаська область"},
	{"Державна установа «Казковий обласний архів»", "90000004", "Вінницька область"},
	{"Комунальне підприємство «Уявтеплоенерго»", "90000005", "Київська область"},
	{"Управління соцзахисту Вигаданської громади", "90000006", "Одеська область"},
	{"Університет неіснуючих наук", "90000007", "м. Київ"},
}

const hour, day = time.Hour, 24 * time.Hour

var samples = []sample{
	{"Папір офісний формату А4, 80 г/м²", 1, "30190000-7", "Офісне устаткування та приладдя різне", []string{"Папір А4, клас C, 500 аркушів", "Папір А3, клас C, 500 аркушів"}, 186_400, 7 * hour, "aboveThreshold", "Постачання офісного паперу для закладів освіти громади.\nДоставка до складу замовника за рахунок постачальника."},
	{"Багатофункціональні пристрої та картриджі до них", 0, "30230000-0", "Компʼютерне обладнання", []string{"Багатофункціональний пристрій А4, лазерний", "Картридж чорний, ресурс 3000 сторінок"}, 742_800, 31 * hour, "aboveThreshold", "Друкарська техніка для приймального відділення."},
	{"Ноутбуки для навчальних кабінетів", 2, "30210000-4", "Машини для обробки даних (апаратна частина)", []string{"Ноутбук 15,6 дюйма, 16 ГБ, 512 ГБ"}, 1_260_000, 2*day + 5*hour, "aboveThreshold", "30 ноутбуків із встановленою операційною системою."},
	{"Послуги із заправки та відновлення картриджів", 5, "50310000-1", "Технічне обслуговування і ремонт офісної техніки", []string{"Заправка картриджа", "Відновлення картриджа із заміною фотобарабана"}, 48_000, 2*day + 9*hour, "belowThreshold", ""},
	{"Сервери та система зберігання даних", 6, "48820000-2", "Сервери", []string{"Сервер стійковий 2U", "Система зберігання даних, 48 ТБ"}, 3_480_000, 4*day + 3*hour, "aboveThresholdEU", "Обладнання для серверної університету. Гарантія не менше 36 місяців."},
	{"Канцелярські товари на перше півріччя", 3, "30190000-7", "Офісне устаткування та приладдя різне", []string{"Папір для друку А4", "Папка-реєстратор", "Скоби для степлера № 24/6"}, 92_350, 4*day + 8*hour, "belowThreshold", ""},
	{"Джерела безперебійного живлення", 4, "31150000-2", "Баласти для розрядних ламп чи трубок", []string{"UPS 1500 ВА", "Акумулятор для UPS, 12 В 9 А·год"}, 415_000, 6*day + 2*hour, "aboveThreshold", "Живлення диспетчерської під час відключень."},
	{"Монітори та клавіатури", 0, "30230000-0", "Компʼютерне обладнання", []string{"Монітор 24 дюйми", "Клавіатура USB з українською розкладкою"}, 238_600, 6*day + 6*hour, "aboveThreshold", ""},
	{"Встановлення точок доступу Wi-Fi у навчальному корпусі", 6, "32420000-3", "Мережеве обладнання", []string{"Точка доступу Wi-Fi 6", "Комутатор на 24 порти"}, 690_000, 9*day + 4*hour, "aboveThreshold", "Монтаж і налаштування разом із прокладанням кабелю."},
	{"Ноутбук для директора <script>alert(1)</script> & бухгалтерії", 2, "30210000-4", "Машини для обробки даних (апаратна частина)", []string{"Ноутбук 14 дюймів"}, 64_000, 9*day + 7*hour, "belowThreshold", "Чужий текст показується як текст, хоч би що в ньому було: <b>не жирний</b>."},
	// Nobody's rule finds the ones below.
	{"Дизельне паливо", 4, "09130000-9", "Нафта і дистиляти", []string{"Дизельне паливо, талони"}, 2_150_000, 3 * day, "aboveThreshold", ""},
	{"Капітальний ремонт покрівлі", 1, "45260000-7", "Покрівельні роботи", []string{"Ремонт покрівлі"}, 5_870_000, 12 * day, "aboveThreshold", ""},
	{"Продукти харчування: крупи та борошно", 1, "15610000-7", "Продукція борошномельно-крупʼяної промисловості", []string{"Крупа гречана", "Борошно пшеничне"}, 312_000, 5 * day, "aboveThreshold", ""},
	{"Папір туалетний і рушники паперові", 0, "33760000-5", "Туалетний папір, носові хустинки, рушники для рук", []string{"Папір туалетний", "Рушники паперові"}, 57_200, 4 * day, "belowThreshold", ""},
	{"Послуги з охорони приміщень", 3, "79710000-4", "Охоронні послуги", []string{"Охорона"}, 640_000, 8 * day, "aboveThreshold", ""},
	{"Медичні рукавички нітрилові", 0, "33140000-3", "Медичні матеріали", []string{"Рукавички нітрилові"}, 158_000, 3 * day, "aboveThreshold", ""},
}

// later appear while the demo is running.
var later = []sample{
	{"Ноутбуки та миші для центру надання послуг", 5, "30210000-4", "Машини для обробки даних (апаратна частина)", []string{"Ноутбук 15,6 дюйма", "Миша бездротова"}, 372_000, 7*day + 1*hour, "aboveThreshold", ""},
	{"Папір копіювальний білий", 6, "30190000-7", "Офісне устаткування та приладдя різне", []string{"Папір А4, клас B"}, 128_900, 5*day + 3*hour, "aboveThreshold", ""},
	{"Сервер для електронного архіву", 3, "48820000-2", "Сервери", []string{"Сервер, 256 ГБ памʼяті"}, 910_000, 10 * day, "aboveThreshold", ""},
}

func (s sample) doc(n int, start time.Time) map[string]any {
	b := buyers[s.buyer]
	stamp := func(t time.Time) string { return t.Format(time.RFC3339) }
	published := start.Add(-time.Duration(2+n%5) * day)
	// Deadlines on a round hour look like real ones.
	end := start.Add(s.closes).Truncate(hour)
	if s.closes > 12*hour {
		end = time.Date(end.Year(), end.Month(), end.Day(), 9+n%9, 0, 0, 0, end.Location())
	}
	var items []any
	for i, name := range s.items {
		items = append(items, map[string]any{
			"id": fmt.Sprintf("%032x", n*1000+i), "description": name, "quantity": float64((i + 1) * 15), "unit": map[string]any{"name": "штука"},
			"classification":  map[string]any{"scheme": "ДК021", "id": s.cpv, "description": s.cpvs},
			"deliveryAddress": map[string]any{"region": b.region, "countryName": "Україна"},
		})
	}
	file := func(id int, title, kind string) map[string]any {
		return map[string]any{"id": fmt.Sprintf("%032x", n*1000+500+id), "title": title, "documentType": kind, "dateModified": stamp(published),
			"url": fmt.Sprintf("https://public-docs.prozorro.gov.ua/get/demo-%d-%d", n, id)}
	}
	docs := []any{file(1, "Тендерна документація.pdf", "biddingDocuments"), file(2, "Проєкт договору.docx", "contractProforma"), file(3, "sign.p7s", "")}
	if n%3 == 0 {
		bad := file(4, "Додаткові вимоги.pdf", "")
		bad["url"] = "https://prozorro.gov.ua.evil.example/get/1"
		docs = append(docs, bad)
	}
	return map[string]any{
		"id": fmt.Sprintf("%032x", 0xde30000+n), "tenderID": fmt.Sprintf("UA-%s-9%05d-a", published.Format("2006-01-02"), n),
		"title": s.title, "description": s.about, "status": "active.tendering", "procurementMethodType": s.method,
		"value":         map[string]any{"amount": s.sum, "currency": "UAH", "valueAddedTaxIncluded": n%2 == 0},
		"enquiryPeriod": map[string]any{"startDate": stamp(published), "endDate": stamp(end.Add(-3 * day))},
		"tenderPeriod":  map[string]any{"startDate": stamp(published), "endDate": stamp(end)},
		"procuringEntity": map[string]any{"name": b.name, "identifier": map[string]any{"scheme": "UA-EDR", "id": b.code, "legalName": b.name},
			"address": map[string]any{"region": b.region}},
		"items": items, "documents": docs,
	}
}
