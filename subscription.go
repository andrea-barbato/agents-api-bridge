package main

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/andrea-barbato/agents-api-bridge/internal/claudecmd"
)

type subscriptionInfo struct {
	Agent    string   `json:"agent"`
	Selected string   `json:"selected"` // empty: normal Claude login
	Accounts []string `json:"accounts"`
	Note     string   `json:"note"`
}

func subscriptions() (subscriptionInfo, error) {
	current, err := claudecmd.Current(homeDir())
	if err != nil {
		return subscriptionInfo{}, err
	}
	names, err := claudecmd.List(homeDir())
	if err != nil {
		return subscriptionInfo{}, err
	}
	return subscriptionInfo{"claude", current, names,
		"New Claude launches in both bridges on this computer use this choice. Open sessions keep their current account until reopened."}, nil
}

func selectSubscription(agent, account string) error {
	if agent != "claude" {
		return errorf("only Claude subscriptions are supported")
	}
	if account == "--default" {
		account = ""
	}
	if err := claudecmd.Select(account, homeDir(), findClaude("")); err != nil {
		return errorf("cannot select subscription: %s", err)
	}
	return nil
}

func (s *server) subscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var input struct {
			Agent   string `json:"agent"`
			Account string `json:"account"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Agent == "" || input.Account == "" {
			reply(w, http.StatusBadRequest, map[string]string{"error": "provide agent and account; use --default for normal Claude login"})
			return
		}
		if err := selectSubscription(input.Agent, input.Account); err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	info, err := subscriptions()
	if err != nil {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, info)
}
