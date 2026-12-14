package main

import (
	"fmt"
	"log"
	"myapp/internal/answerexport"
	"myapp/internal/followup"
	"myapp/internal/sms"
	"myapp/internal/studysettings"
	_ "myapp/migrations"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/plugins/migratecmd"
	"github.com/pocketbase/pocketbase/tools/cron"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/pocketbase/pocketbase/tools/types"
)

func isDevEnv() bool {
	isGoRun := strings.HasPrefix(os.Args[0], os.TempDir())
	return isGoRun
}

var unauthorizedErr = apis.NewUnauthorizedError("Invalid or expired OTP token", nil)
var notFoundErr = apis.NewNotFoundError("User not found", nil)
var badRequestErr = apis.NewBadRequestError("Invalid request", nil)
var testLoginIDPattern = regexp.MustCompile(`^[a-z0-9]{15}$`)

const WEB_URL = "https://pre-rt.test.appadem.in"
const API_URL = "https://pre-rt-api.test.appadem.in"

// Deployment defaults stay unchanged; local development sets these explicitly.
func configuredURL(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return strings.TrimRight(value, "/")
	}
	return fallback
}

func testLoginUserID() (string, bool) {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "test") {
		return "", false
	}

	id := strings.TrimSpace(os.Getenv("TEST_LOGIN_USER_ID"))
	if !testLoginIDPattern.MatchString(id) {
		return "", false
	}

	return id, true
}

func isTestLoginUser(user *core.Record) bool {
	id, enabled := testLoginUserID()
	return enabled && user.Id == id
}

func getOrCreateTestLoginUser(app *pocketbase.PocketBase) (*core.Record, error) {
	id, enabled := testLoginUserID()
	if !enabled {
		return nil, fmt.Errorf("test login is disabled")
	}

	user, err := app.FindRecordById("users", id)
	if err == nil {
		return user, nil
	}

	collection, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return nil, err
	}

	user = core.NewRecord(collection)
	user.Set("id", id)
	user.Set("diagnosis", "cervix")
	user.Set("code", "TEST")
	user.SetRandomPassword()

	if err := app.Save(user); err != nil {
		// A simultaneous first login may have created the same account.
		if existing, findErr := app.FindRecordById("users", id); findErr == nil {
			return existing, nil
		}
		return nil, err
	}

	return user, nil
}

func resetTestLoginUser(app core.App, userID string, treatmentStart time.Time, diagnosis string, userType string) (int, error) {
	deletedAnswers := 0
	err := app.RunInTransaction(func(txApp core.App) error {
		answers, err := txApp.FindRecordsByFilter(
			"answers",
			"user = {:user}",
			"",
			0,
			0,
			dbx.Params{"user": userID},
		)
		if err != nil {
			return err
		}

		for _, answer := range answers {
			if err := txApp.Delete(answer); err != nil {
				return err
			}
			deletedAnswers++
		}

		otps, err := txApp.FindRecordsByFilter(
			"otp",
			"user = {:user}",
			"",
			0,
			0,
			dbx.Params{"user": userID},
		)
		if err != nil {
			return err
		}

		for _, otp := range otps {
			if err := txApp.Delete(otp); err != nil {
				return err
			}
		}

		user, err := txApp.FindRecordById("users", userID)
		if err != nil {
			return err
		}
		user.Set("treatmentStart", treatmentStart)
		user.Set("treatmentEnd", "")
		user.Set("diagnosis", diagnosis)
		user.Set("type", userType)

		return txApp.Save(user)
	})

	return deletedAnswers, err
}

func createOtp(app core.App, user *core.Record) (*core.Record, error) {
	return createOtpWithExpiration(app, user, false)
}

func getLastCreatedUserWithDiagnosis(app *pocketbase.PocketBase, diagnosis string) (*core.Record, error) {
	users, err := app.FindRecordsByFilter("users", "diagnosis = {:diagnosis}", "-created", 1, 0, dbx.Params{
		"diagnosis": diagnosis,
	})
	if err != nil {
		println("error", err)
		return nil, err
	}

	if len(users) == 0 {
		return nil, nil
	}

	return users[0], nil
}

func createOtpWithExpiration(app core.App, user *core.Record, useLongExpiration bool) (*core.Record, error) {
	collection, err := app.FindCollectionByNameOrId("otp")
	if err != nil {
		return nil, err
	}

	record := core.NewRecord(collection)

	if useLongExpiration {
		record.Set("expiration", time.Now().AddDate(0, 0, 7))
	} else {
		record.Set("expiration", time.Now().Add(time.Hour))
	}

	record.Set("user", user.Id)
	record.Set("attempts", 0)
	record.Set("password", security.RandomStringWithAlphabet(6, "0123456789"))

	if err := app.Save(record); err != nil {
		return nil, err
	}
	return record, nil
}

func sendText(phoneNumber string, text string) error {
	if isDevEnv() {
		// just print the message to console
		log.Println("Sending message to", phoneNumber, ":", text)
		return nil
	}
	return (sms.Sender{
		Username: os.Getenv("ELKS_API_USERNAME"),
		Password: os.Getenv("ELKS_API_PASSWORD"),
	}).Send(phoneNumber, text)
}

func sendTreatmentEndReminder(app *pocketbase.PocketBase, user *core.Record) {
	settings, err := studysettings.Load(app)
	if err != nil {
		app.Logger().Error("Skipping treatment-end reminder: invalid study settings", "error", err)
		return
	}
	link := configuredURL("WEB_URL", WEB_URL) + "/forms/" + settings.TreatmentEndQuestionnaire

	sendText(user.GetString("phoneNumber"), "Hej! Det är nu 5 veckor efter behandlingsstart, du kan fylla i slutdatum här: "+link)
}

func answeredQuestionnaire(answeredDate time.Time, occurance string) bool {
	var nextDueDate time.Time

	switch occurance {
	case "daily":
		// Add one day to the answered date, but ignore the time
		nextDueDate = answeredDate.AddDate(0, 0, 1) // Add one day
	case "weekly":
		weekday := answeredDate.Weekday()
		var daysUntilMonday int
		if weekday == time.Sunday {
			daysUntilMonday = 1
		} else {
			daysUntilMonday = (8 - int(weekday)) % 7
		}
		nextDueDate = answeredDate.AddDate(0, 0, daysUntilMonday)
	default:
		// Optionally handle unexpected occurrence value
		return false
	}
	nextDueDate = time.Date(nextDueDate.Year(), nextDueDate.Month(), nextDueDate.Day(), 0, 0, 0, 0, nextDueDate.Location())

	// Get the current date
	currentDate := time.Now()

	return nextDueDate.After(currentDate)
}

func userShouldBeRemindedAboutTreatmentEnd(user *core.Record) bool {
	// does user already have a treatment end date?
	treatmentEnd := user.GetDateTime("treatmentEnd").Time()

	// if its set no need to be reminded
	if !treatmentEnd.IsZero() {
		return false
	}
	// send reminder if day is 5 weeks after treatment start
	treatmentStart := user.GetDateTime("treatmentStart").Time()
	fiveWeeksAfterTreatmentStart := treatmentStart.AddDate(0, 0, 35)

	today := time.Now()

	// check if today is the day 5 weeks after treatment start
	if today.Year() == fiveWeeksAfterTreatmentStart.Year() && today.YearDay() == fiveWeeksAfterTreatmentStart.YearDay() {
		return true
	}

	return false
}

func startDateForDailyQuestionnaires(user *core.Record) *time.Time {
	treatmentStart := user.GetDateTime("treatmentStart").Time()
	treatmentEnd := user.GetDateTime("treatmentEnd").Time()

	if treatmentStart.IsZero() {
		return nil
	}

	if user.GetString("type") == "PRE" {
		temp := treatmentStart.AddDate(0, 0, -14)
		return &temp
	}

	if !treatmentEnd.IsZero() {
		temp := treatmentEnd.AddDate(0, 0, 14)
		return &temp
	}

	return nil
}

func endDateForDailyQuestionnaires(user *core.Record) *time.Time {
	treatmentEnd := user.GetDateTime("treatmentEnd").Time()

	if treatmentEnd.IsZero() {
		return nil
	}

	if user.GetString("type") == "PRE" {
		return &treatmentEnd
	}

	temp := treatmentEnd.AddDate(0, 0, 56)
	return &temp
}

func validateDailyAnswerDate(app core.App, answer *core.Record, now time.Time) error {
	settings, err := app.FindFirstRecordByData("studySettings", "key", "default")
	if err != nil {
		return err
	}
	if answer.GetString("questionnaire") != settings.GetString("dailyQuestionnaire") {
		return nil
	}
	user, err := app.FindRecordById("users", answer.GetString("user"))
	if err != nil {
		return err
	}
	start, end := startDateForDailyQuestionnaires(user), endDateForDailyQuestionnaires(user)
	date := answer.GetDateTime("date")
	if start == nil || date.IsZero() {
		return apis.NewBadRequestError("Datumet ligger utanför perioden för dagliga formulär.", nil)
	}
	// These are study calendar dates, not elapsed 24-hour periods.
	location, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		return err
	}
	day, last := date.Time().Format(time.DateOnly), now.In(location).Format(time.DateOnly)
	if end != nil && end.Format(time.DateOnly) < last {
		last = end.Format(time.DateOnly)
	}
	if day < start.Format(time.DateOnly) || day > last {
		return apis.NewBadRequestError("Datumet ligger utanför perioden för dagliga formulär.", nil)
	}
	return nil
}

func userShouldBeNotified(user *core.Record) bool {
	startDate := startDateForDailyQuestionnaires(user)
	endDate := endDateForDailyQuestionnaires(user)

	if startDate == nil || endDate == nil {
		return false
	}

	return time.Now().After(*startDate) && time.Now().Before(*endDate)
}

func checkAndSendNotification(app *pocketbase.PocketBase, user *core.Record, questionnaire *core.Record) {
	answers, _ := app.FindRecordsByFilter("answers", "user = {:user} && questionnaire = {:questionnaire}", "-date", 1, 0, dbx.Params{
		"user":          user.Id,
		"questionnaire": questionnaire.Id,
	})

	for _, answer := range answers {
		if answer != nil && answeredQuestionnaire(answer.Get("date").(types.DateTime).Time(), questionnaire.Get("occurrence").(string)) {
			// log.Println("Already answered")
			return
		}
	}

	date := time.Now().Format("2006-01-02")
	link := configuredURL("WEB_URL", WEB_URL) + "/forms/" + questionnaire.Id + "?date=" + date

	sendText(user.GetString("phoneNumber"), "Hej! Glöm inte att svara på din enkät idag!"+link)
}

func otpCreateHandler(deliver func(string, string) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		data := struct {
			PhoneNumber string `json:"phoneNumber"`
		}{}

		if err := e.BindBody(&data); err != nil {
			log.Println("bind error", err)
			return badRequestErr
		}

		user, err := e.App.FindFirstRecordByData("users", "phoneNumber", data.PhoneNumber)
		if err != nil {
			return notFoundErr
		}
		if isTestLoginUser(user) {
			return notFoundErr
		}

		record, err := createOtp(e.App, user)

		if err != nil {
			return badRequestErr
		}

		if err := deliver(data.PhoneNumber, "Din engångskod är: "+record.GetString("password")); err != nil {
			_ = e.App.Delete(record)
			return apis.NewInternalServerError("Code delivery failed", nil)
		}

		return e.JSON(200, map[string]string{"id": record.Id})
	}
}

func main() {
	app := pocketbase.New()

	isGoRun := strings.HasPrefix(os.Args[0], os.TempDir())

	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		Automigrate: isGoRun,
	})

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		scheduler := cron.New()

		se.Router.Bind(apis.Gzip())
		se.Router.PUT("/treatment-end", studysettings.HandleTreatmentEnd).Bind(apis.RequireAuth("users"))

		se.Router.GET("/data-export/{id}", answerexport.Download)

		se.Router.POST("/otp-create", otpCreateHandler(sendText))

		if testUserID, enabled := testLoginUserID(); enabled {
			se.Router.GET("/test-login", func(e *core.RequestEvent) error {
				return e.JSON(200, map[string]any{
					"enabled": true,
					"userId":  testUserID,
				})
			})

			se.Router.POST("/test-login", func(e *core.RequestEvent) error {
				user, err := getOrCreateTestLoginUser(app)
				if err != nil {
					log.Println("test login error", err)
					return apis.NewInternalServerError("Test login failed", nil)
				}

				return apis.RecordAuthResponse(e, user, "test", nil)
			})

			se.Router.POST("/test-login/reset", func(e *core.RequestEvent) error {
				requestInfo, err := e.RequestInfo()
				if err != nil || requestInfo.Auth == nil || !isTestLoginUser(requestInfo.Auth) {
					return apis.NewForbiddenError("Test account required", nil)
				}

				data := struct {
					TreatmentStart string `json:"treatmentStart"`
					Diagnosis      string `json:"diagnosis"`
					UserType       string `json:"type"`
				}{}
				if err := e.BindBody(&data); err != nil {
					return apis.NewBadRequestError("Treatment start date required", nil)
				}

				treatmentStart, err := time.Parse(time.DateOnly, data.TreatmentStart)
				if err != nil {
					return apis.NewBadRequestError("Valid treatment start date required", nil)
				}

				if data.Diagnosis != "anal" && data.Diagnosis != "corpus" && data.Diagnosis != "cervix" {
					return apis.NewBadRequestError("Valid diagnosis required", nil)
				}

				if data.UserType != "PRE" && data.UserType != "POST" {
					return apis.NewBadRequestError("Valid user type required", nil)
				}

				deletedAnswers, err := resetTestLoginUser(
					app,
					requestInfo.Auth.Id,
					treatmentStart,
					data.Diagnosis,
					data.UserType,
				)
				if err != nil {
					log.Println("test account reset error", err)
					return apis.NewInternalServerError("Test account reset failed", nil)
				}

				return e.JSON(200, map[string]int{"deletedAnswers": deletedAnswers})
			})
		}

		se.Router.POST("/otp-verify", func(e *core.RequestEvent) error {
			println("/POST otp-verify")
			data := struct {
				VerifyToken string `json:"verifyToken"`
				OTP         string `json:"otp"`
			}{}

			if err := e.BindBody(&data); err != nil {
				log.Println("bind error", err)
				return unauthorizedErr
			}

			record, err := app.FindRecordById("otp", data.VerifyToken)
			if err != nil {
				return unauthorizedErr
			}

			if record.GetDateTime("expiration").Time().Before(time.Now()) {
				app.Delete(record)
				return unauthorizedErr
			}

			if !security.Equal(record.GetString("password"), data.OTP) {
				attempts := record.GetInt("attempts") + 1
				if attempts > 3 {
					app.Delete(record)
					return unauthorizedErr
				}

				record.Set("attempts", attempts)
				if err := app.Save(record); err != nil {
					log.Println("save error", err)
				}

				return unauthorizedErr
			}

			if err := app.ExpandRecord(record, []string{"user"}, nil); len(err) > 0 {
				log.Println("expand error", err)
				return unauthorizedErr
			}

			user := record.ExpandedOne("user")
			if user == nil {
				return unauthorizedErr
			}

			defer app.Delete(record)
			return apis.RecordAuthResponse(e, user, "user", nil)
		})

		se.Router.GET("/daily-schedule", func(e *core.RequestEvent) error {
			info, err := e.RequestInfo()

			authRecord := info.Auth

			if authRecord == nil {
				return unauthorizedErr
			}

			user, err := app.FindRecordById("users", authRecord.Id)
			if err != nil {
				return notFoundErr
			}

			startDate := startDateForDailyQuestionnaires(user)
			endDate := endDateForDailyQuestionnaires(user)

			response := map[string]interface{}{}
			if startDate != nil {
				response["startDate"] = startDate.Format("2006-01-02")
			} else {
				response["startDate"] = nil
			}
			if endDate != nil {
				response["endDate"] = endDate.Format("2006-01-02")
			} else {
				response["endDate"] = nil
			}
			return e.JSON(200, response)
		})

		scheduler.MustAdd("notifications", "0 18 * * *", func() {
			users, err := app.FindRecordsByFilter("users", "phoneNumber != ''", "", 0, 0, nil)
			if err != nil {
				log.Println("error", err)
			}

			questionnaire, _ := app.FindFirstRecordByFilter("questionnaires", "occurrence = 'daily'")

			for _, user := range users {
				if userShouldBeNotified(user) {
					checkAndSendNotification(app, user, questionnaire)
				}
			}
		})

		scheduler.MustAdd("treatment-end-reminders", "0 17 * * *", func() {
			users, err := app.FindRecordsByFilter("users", "phoneNumber != ''", "", 0, 0, nil)
			if err != nil {
				log.Println("error", err)
			}

			for _, user := range users {
				if userShouldBeRemindedAboutTreatmentEnd(user) {
					sendTreatmentEndReminder(app, user)
				}
			}
		})

		// Keep the existing jobs' clock unchanged. Follow-up invitations run at
		// 18:00 Swedish local time, including daylight-saving changes.
		followupScheduler := cron.New()
		stockholm, err := time.LoadLocation("Europe/Stockholm")
		if err != nil {
			return err
		}
		followupScheduler.SetTimezone(stockholm)
		followupScheduler.MustAdd("three-month-followup", "0 18 * * *", func() {
			skipUserID, _ := testLoginUserID()
			sent, err := (followup.Runner{App: app, Send: sendText,
				WebURL: configuredURL("WEB_URL", WEB_URL), SkipUserID: skipUserID,
			}).Run(time.Now())
			if err != nil {
				app.Logger().Error("Follow-up reminder check failed", "error", err)
			}
			if sent > 0 {
				app.Logger().Info("Follow-up reminders accepted", "count", sent)
			}
		})
		if os.Getenv("DISABLE_REMINDERS") != "true" {
			followupScheduler.Start()
			scheduler.Start()
		}
		app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
			followupScheduler.Stop()
			scheduler.Stop()
			return e.Next()
		})
		return se.Next()
	})

	app.OnRecordCreate("users").BindFunc(func(e *core.RecordEvent) error {
		diagnosis := e.Record.GetString("diagnosis")

		if diagnosis == "cervix" {
			e.Record.Set("type", "POST")
		} else {
			previousUser, err := getLastCreatedUserWithDiagnosis(app, diagnosis)

			if err != nil {
				return err
			}

			if previousUser != nil {
				if previousUser.GetString("type") == "POST" {
					e.Record.Set("type", "PRE")
				} else {
					e.Record.Set("type", "POST")
				}
			} else {
				e.Record.Set("type", "PRE")
			}
		}

		return e.Next()
	})

	app.OnRecordAfterCreateSuccess("users").BindFunc(func(e *core.RecordEvent) error {
		if isTestLoginUser(e.Record) {
			return nil
		}

		phoneNumber := e.Record.GetString("phoneNumber")

		otp, err := createOtpWithExpiration(app, e.Record, true)

		if err != nil {
			return badRequestErr
		}

		link := configuredURL("WEB_URL", WEB_URL) + "/login/" + otp.Id + "?code=" + otp.GetString("password")

		sendText(phoneNumber, "Välkommen till Sahlgrenska forskningsprojekt PreRT. registrera dig här: "+link)

		return nil
	})

	app.OnRecordAfterCreateSuccess("answers").BindFunc(func(e *core.RecordEvent) error {
		return studysettings.SyncTreatmentEnd(e.App, e.Record)
	})

	app.OnRecordCreateRequest("answers").BindFunc(func(e *core.RecordRequestEvent) error {
		if !e.HasSuperuserAuth() {
			if e.Auth == nil || e.Auth.Collection().Name != "users" || e.Record.GetString("user") != e.Auth.Id {
				return apis.NewForbiddenError("Svar kan bara sparas för ditt eget konto.", nil)
			}
			if err := validateDailyAnswerDate(e.App, e.Record, time.Now()); err != nil {
				return err
			}
		}
		return e.Next()
	})

	app.OnRecordAfterCreateSuccess("exports").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("link", fmt.Sprintf("%s/data-export/%s", configuredURL("API_URL", API_URL), e.Record.Id))

		// save
		if err := e.App.Save(e.Record); err != nil {
			log.Println("export saved")
		}

		return e.Next()
	})

	log.Println("isDevEnv", isDevEnv())

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}

}
