package service

// Scopes of an integration: shared by the whole facility (admins manage it) or personal to one user.
const (
	ScopeFacility = "facility"
	ScopeUser     = "user"
)

// App is one entry of the connected-apps catalogue. The wording is server data so it can change without a web release.
type App struct {
	Key, Name, Description, Scope, Can string
	// Launched is false for apps that cannot be connected yet.
	Launched bool
}

// Catalogue lists the apps in display order.
var Catalogue = []App{
	{Key: "satusehat", Name: "SATUSEHAT", Description: "Sends visit and diagnosis records to the national health data platform.", Scope: ScopeFacility,
		Can: "send visit records and read patient IDs. It cannot see messages.", Launched: true},
	{Key: "bpjs_pcare", Name: "BPJS P-Care", Description: "Checks BPJS membership and claims visits for BPJS patients.", Scope: ScopeFacility,
		Can: "check eligibility and submit claims.", Launched: true},
	{Key: "google_calendar", Name: "Google Calendar", Description: "Shows your appointments next to your personal calendar.", Scope: ScopeUser,
		Can: "add and update appointment events. Patient names are hidden.", Launched: true},
	{Key: "whatsapp_reminders", Name: "WhatsApp reminders", Description: "Sends appointment reminders and confirmations to parents.", Scope: ScopeFacility,
		Can: "send messages to numbers you booked. It cannot read replies.", Launched: true},
	{Key: "medikmu_lab", Name: "Medikmu Laboratory", Description: "Sends lab orders and brings results back to Lab results.", Scope: ScopeFacility,
		Can: "send orders and receive results for your patients.", Launched: false},
	{Key: "apotek_network", Name: "Apotek partner network", Description: "Send prescriptions straight to a pharmacy near the patient.", Scope: ScopeFacility,
		Can: "receive signed prescriptions you choose to send.", Launched: false},
	{Key: "accounting_export", Name: "Accounting export", Description: "Exports invoices and payouts to your accountant every month.", Scope: ScopeFacility,
		Can: "read invoices and payouts. It cannot change them.", Launched: false},
}

func appByKey(key string) (App, bool) {
	for _, a := range Catalogue {
		if a.Key == key {
			return a, true
		}
	}
	return App{}, false
}
