package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

type ProfileResponse struct {
	FirstName string   `json:"first_name"`
	LastName  string   `json:"last_name"`
	Country   string   `json:"country"`
	Age       int      `json:"age"`
	Contacts  Contacts `json:"contacts"`
	Skills    []string `json:"skills"`
}
type Contacts struct {
	Email    string `json:"email,omitempty"`
	Phone    string `json:"phone,omitempty"`
	LinkedIn string `json:"linkedin,omitempty"`
	Twitter  string `json:"twitter,omitempty"`
}

type Profile struct {
	FirstName string   `json:"first_name"`
	LastName  string   `json:"last_name"`
	Country   string   `json:"country"`
	Age       int      `json:"age"`
	Contacts  Contacts `json:"contacts"`
	Skills    []string `json:"skills"`
}

func dbConnString() string {
	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s",
		os.Getenv("DB_USER"),
		os.Getenv("DB_PASSWORD"),
		os.Getenv("DB_HOST"),
		os.Getenv("DB_PORT"),
		os.Getenv("DB_NAME"),
	)
}
func createProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	username, ok := r.Context().Value("username").(string)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var p Profile
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return
	}

	if p.FirstName == "" || p.LastName == "" || p.Country == "" {
		http.Error(w, "Missing required fields", http.StatusBadRequest)
		return
	}
	if p.Age < 0 || p.Age > 120 {
		http.Error(w, "Invalid age", http.StatusBadRequest)
		return
	}

	// Get user ID
	var uid int
	err := db.QueryRow(r.Context(),
		`SELECT id FROM userbase WHERE username=$1`,
		username,
	).Scan(&uid)
	if err != nil {
		http.Error(w, "User not found", http.StatusUnauthorized)
		return
	}

	tx, err := db.Begin(r.Context())
	if err != nil {
		http.Error(w, "Transaction start failed", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(r.Context())

	// Marshal contacts
	contacts, err := json.Marshal(p.Contacts)
	if err != nil {
		http.Error(w, "Invalid contacts format", http.StatusBadRequest)
		return
	}

	// 1️⃣ UPSERT profile
	_, err = tx.Exec(r.Context(),
		`INSERT INTO profiles 
		(user_id, first_name, last_name, country, age, contacts)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (user_id)
		DO UPDATE SET
			first_name = EXCLUDED.first_name,
			last_name  = EXCLUDED.last_name,
			country    = EXCLUDED.country,
			age        = EXCLUDED.age,
			contacts   = EXCLUDED.contacts`,
		uid,
		p.FirstName,
		p.LastName,
		p.Country,
		p.Age,
		contacts,
	)
	if err != nil {
		http.Error(w, "Failed to save profile", http.StatusInternalServerError)
		return
	}

	// 2️⃣ Clean Skills
	skillSet := make(map[string]struct{})
	var cleanSkills []string

	for _, skill := range p.Skills {
		skill = strings.TrimSpace(skill)
		if skill == "" {
			continue
		}
		if _, exists := skillSet[skill]; !exists {
			skillSet[skill] = struct{}{}
			cleanSkills = append(cleanSkills, skill)
		}
	}

	if len(cleanSkills) > 0 {

		// 3️⃣ Insert missing skills
		_, err = tx.Exec(r.Context(),
			`INSERT INTO skills (name)
			 SELECT UNNEST($1::text[])
			 ON CONFLICT (name) DO NOTHING`,
			cleanSkills,
		)
		if err != nil {
			http.Error(w, "Failed to insert skills", http.StatusInternalServerError)
			return
		}

		// 4️⃣ Fetch skill IDs
		rows, err := tx.Query(r.Context(),
			`SELECT id, name FROM skills WHERE name = ANY($1)`,
			cleanSkills,
		)
		if err != nil {
			http.Error(w, "Failed to fetch skills", http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		skillMap := make(map[string]int)
		for rows.Next() {
			var id int
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				http.Error(w, "Skill scan error", http.StatusInternalServerError)
				return
			}
			skillMap[name] = id
		}

		// 5️⃣ Delete old mappings (for update case)
		_, err = tx.Exec(r.Context(),
			`DELETE FROM user_skills WHERE user_id = $1`,
			uid,
		)
		if err != nil {
			http.Error(w, "Failed to reset user skills", http.StatusInternalServerError)
			return
		}

		// 6️⃣ Insert mappings
		var skillIDs []int
		for _, skill := range cleanSkills {
			if id, ok := skillMap[skill]; ok {
				skillIDs = append(skillIDs, id)
			}
		}

		if len(skillIDs) > 0 {
			_, err = tx.Exec(r.Context(),
				`INSERT INTO user_skills (user_id, skill_id)
				 SELECT $1, UNNEST($2::int[])
				 ON CONFLICT DO NOTHING`,
				uid,
				skillIDs,
			)
			if err != nil {
				http.Error(w, "Failed to map user skills", http.StatusInternalServerError)
				return
			}
		}
	} else {
		// If no skills sent, remove existing mappings
		_, err = tx.Exec(r.Context(),
			`DELETE FROM user_skills WHERE user_id = $1`,
			uid,
		)
		if err != nil {
			http.Error(w, "Failed to reset user skills", http.StatusInternalServerError)
			return
		}
	}

	// 7️⃣ Commit
	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, "Transaction commit failed", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"message": "Profile saved successfully",
	})
}

var db *pgx.Conn

type user struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

var secretKey = []byte(os.Getenv("JWT_SECRET"))

func createuserDB() {
	_, err := db.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS UserBase (
  id SERIAL PRIMARY KEY,
  username VARCHAR UNIQUE,
  password TEXT NOT NULL);`)
	if err != nil {
		fmt.Errorf("error", err)
	}
}

func createSkillsDB() {

	_, err := db.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS skills (
		id SERIAL PRIMARY KEY,
		name TEXT UNIQUE NOT NULL
	);`)
	if err != nil {
		fmt.Errorf("error", err)
	}

	_, err = db.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS user_skills (
		user_id INT REFERENCES userbase(id) ON DELETE CASCADE,
		skill_id INT REFERENCES skills(id) ON DELETE CASCADE,
		PRIMARY KEY (user_id, skill_id)
	);`)
	if err != nil {
		fmt.Errorf("error", err)
	}

	_, err = db.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS user_learning (
		user_id INT REFERENCES userbase(id) ON DELETE CASCADE,
		skill_id INT REFERENCES skills(id) ON DELETE CASCADE,
		PRIMARY KEY (user_id, skill_id)
	);`)
	if err != nil {
		fmt.Errorf("error", err)
	}
}
func createProfileDB() {
	_, err := db.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS profiles (
    user_id INT PRIMARY KEY REFERENCES userbase(id) ON DELETE CASCADE,
    first_name TEXT NOT NULL,
    last_name TEXT NOT NULL,
    country TEXT NOT NULL,
    age INT,
    contacts JSONB   -- optional & flexible
);`)
	if err != nil {
		fmt.Errorf("error", err)
	}
}

func refreshTokenTable() {
	_, err := db.Exec(context.Background(), `CREATE TABLE IF NOT EXISTS refresh_tokens (
    id SERIAL PRIMARY KEY,
    user_id INT REFERENCES userbase(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    created_at TIMESTAMP DEFAULT NOW()
);`)
	if err != nil {
		log.Panic(err)
	}
}
func signup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var u user
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if u.Username == "" || u.Password == "" {
		http.Error(w, "Username and password required", http.StatusBadRequest)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(u.Password), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Failed to hash password", http.StatusInternalServerError)
		return
	}
	_, err = db.Exec(context.Background(), "INSERT INTO UserBase (username,password) VALUES ($1,$2)", u.Username, hash)
	if err != nil {
		http.Error(w, "User already exists", http.StatusConflict)
		fmt.Println("Error", err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	fmt.Fprint(w, "User created successfully")
}
func verifyToken(tokenString string) (string, error) {
	token, err := jwt.Parse(tokenString, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("Unexpected signing metthod")
		}
		return secretKey, nil
	})
	if err != nil {
		return "", err
	}
	if !token.Valid {
		return "", fmt.Errorf("invalid token")
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return "", fmt.Errorf("invalid claims")
	}
	username, ok := claims["username"].(string)
	if !ok {
		return "", fmt.Errorf("username missing")
	}
	return username, nil

}
func createAcessToken(username string) (string, error) {

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"username": username,
		"exp":      time.Now().Add(time.Minute * 15).Unix(),
	})
	tokenString, err := token.SignedString(secretKey)
	if err != nil {
		return "", err
	}
	return tokenString, nil
}
func createRefreshToken(username string) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"username": username,
		"exp":      time.Now().Add(time.Hour * 24 * 31).Unix(),
	})
	tokenstring, err := token.SignedString(secretKey)
	if err != nil {
		return "", err
	}
	return tokenstring, nil
}
func JWTMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			http.Error(w, "No authorization header", http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(authHeader, "Bearer ") {
			http.Error(w, "Invalid authorization format", http.StatusUnauthorized)
			return
		}
		tokenString := strings.TrimPrefix(authHeader, "Bearer ")
		username, err := verifyToken(tokenString)
		if err != nil {
			http.Error(w, "Invalid or expired token", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), "username", username)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
func profile(w http.ResponseWriter, r *http.Request) {
	username, ok := r.Context().Value("username").(string)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var uid int
	err := db.QueryRow(r.Context(), `SELECT id FROM userbase WHERE username=$1`, username).Scan(&uid)
	if err != nil {
		http.Error(w, "User not found", http.StatusUnauthorized)
		return
	}
	query := `
	SELECT 
		p.first_name,
		p.last_name,
		p.country,
		p.age,
		p.contacts,
		COALESCE(array_agg(s.name) FILTER (WHERE s.name IS NOT NULL), '{}') AS skills
	FROM profiles p
	LEFT JOIN user_skills us ON p.user_id = us.user_id
	LEFT JOIN skills s ON us.skill_id = s.id
	WHERE p.user_id = $1
	GROUP BY p.user_id;
	`
	var resp ProfileResponse
	var contactsBytes []byte

	err = db.QueryRow(r.Context(), query, uid).Scan(
		&resp.FirstName,
		&resp.LastName,
		&resp.Country,
		&resp.Age,
		&contactsBytes,
		&resp.Skills,
	)
	if err != nil {
		http.Error(w, "Profile not found", http.StatusNotFound)
		return
	}

	// Unmarshal contacts JSONB
	if err := json.Unmarshal(contactsBytes, &resp.Contacts); err != nil {
		http.Error(w, "Failed to parse contacts", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)

}
func loginHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var u user
	err := json.NewDecoder(r.Body).Decode(&u)
	if err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	var hashedPassword string
	err = db.QueryRow(context.Background(), "SELECT password FROM UserBase where username=$1", u.Username).Scan(&hashedPassword)
	if err != nil {
		http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}
	err = bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(u.Password))
	if err != nil {
		http.Error(w, "Invalid password", http.StatusUnauthorized)
		return
	}
	access_token, err := createAcessToken(u.Username)
	if err != nil {
		http.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}
	refresh_token, err := createRefreshToken(u.Username)
	if err != nil {
		http.Error(w, "failed to generate refreshtoken", http.StatusInternalServerError)
		return
	}

	query := `
		INSERT INTO refresh_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, $3);
	`
	var uid int
	err = db.QueryRow(context.Background(), `SELECT id FROM userbase WHERE username=$1;`, u.Username).Scan(&uid)
	expiresAt := time.Now().Add(31 * 24 * time.Hour)
	db.Exec(context.Background(), `DELETE FROM refresh_tokens WHERE user_id = $1;`, uid)
	hashed_token, err := bcrypt.GenerateFromPassword([]byte(refresh_token), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Error hasing password", http.StatusInternalServerError)
	}
	_, err = db.Exec(context.Background(), query, uid, hashed_token, expiresAt)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"access_token":  access_token,
		"refresh_token": refresh_token,
	})
	return
}
func refreshHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		User_id      int    `json:"user_id"`
		RefreshToken string `json:"refresh_token"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, "Wrong json format", http.StatusBadRequest)
		return
	}
	var hashed_token string
	var expires_at time.Time
	err = db.QueryRow(context.Background(), `SELECT token_hash,expires_at FROM refresh_tokens WHERE user_id=$1`, req.User_id).Scan(&hashed_token, &expires_at)
	if err != nil {
		http.Error(w, "User logged out", http.StatusUnauthorized)
		return
	}
	if time.Now().After(expires_at) {
		http.Error(w, "Refresh Token expired", http.StatusUnauthorized)
		return
	}
	err = bcrypt.CompareHashAndPassword([]byte(hashed_token), []byte(req.RefreshToken))
	if err != nil {
		http.Error(w, "Invalid Token", http.StatusUnauthorized)
		return
	}
	//inserting and generating new refresh tokens
	_, err = db.Exec(context.Background(),
		`DELETE FROM refresh_tokens WHERE user_id=$1`,
		req.User_id,
	)
	if err != nil {
		http.Error(w, "Failed to rotate refresh token", http.StatusInternalServerError)
		return
	}

	var username string
	err = db.QueryRow(context.Background(),
		`SELECT username FROM userbase WHERE id=$1`,
		req.User_id,
	).Scan(&username)

	if err != nil {
		http.Error(w, "User not found", http.StatusUnauthorized)
		return
	}

	accessToken, err := createAcessToken(username)
	if err != nil {
		http.Error(w, "Failed to create access token", http.StatusInternalServerError)
		return
	}

	newRefreshToken, err := createRefreshToken(username)
	if err != nil {
		http.Error(w, "Failed to create refresh token", http.StatusInternalServerError)
		return
	}

	hashedToken, err := bcrypt.GenerateFromPassword([]byte(newRefreshToken), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Failed to hash refresh token", http.StatusInternalServerError)
		return
	}

	expiresAt := time.Now().Add(31 * 24 * time.Hour)

	_, err = db.Exec(context.Background(),
		`INSERT INTO refresh_tokens (user_id, token_hash, expires_at)
	 VALUES ($1,$2,$3)`,
		req.User_id,
		hashedToken,
		expiresAt,
	)

	if err != nil {
		http.Error(w, "Failed to store refresh token", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"access_token":  accessToken,
		"refresh_token": newRefreshToken,
	})

}
func logoutHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	username, ok := r.Context().Value("username").(string)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var uid int
	err := db.QueryRow(context.Background(),
		`SELECT id FROM userbase WHERE username=$1`,
		username,
	).Scan(&uid)

	if err != nil {
		http.Error(w, "User not found", http.StatusUnauthorized)
		return
	}

	_, err = db.Exec(context.Background(),
		`DELETE FROM refresh_tokens WHERE user_id=$1`,
		uid,
	)

	if err != nil {
		http.Error(w, "Failed to logout", http.StatusInternalServerError)
		return
	}

	json.NewEncoder(w).Encode(map[string]string{
		"message": "Logged out successfully",
	})
}
func matchesHandler(w http.ResponseWriter, r *http.Request) {

	username, ok := r.Context().Value("username").(string)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var uid int
	err := db.QueryRow(context.Background(),
		`SELECT id FROM userbase WHERE username=$1`,
		username,
	).Scan(&uid)

	if err != nil {
		http.Error(w, "User not found", http.StatusUnauthorized)
		return
	}

	query := `
	SELECT DISTINCT u.username
	FROM userbase u
	JOIN user_skills us2 ON u.id = us2.user_id
	JOIN user_learning ul1 ON ul1.skill_id = us2.skill_id
	JOIN user_skills us1 ON us1.user_id = $1
	JOIN user_learning ul2 ON ul2.skill_id = us1.skill_id
	WHERE ul1.user_id = $1
	AND ul2.user_id = u.id
	AND u.id != $1;
	`

	rows, err := db.Query(context.Background(), query, uid)
	if err != nil {
		http.Error(w, "Failed to find matches", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var matches []string

	for rows.Next() {
		var user string
		rows.Scan(&user)
		matches = append(matches, user)
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"matches": matches,
	})
}
func main() {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbConnString())
	if err != nil {
		fmt.Errorf("error", err)
	}
	db = conn
	createuserDB()
	createSkillsDB()
	createProfileDB()
	defer db.Close(ctx)
	http.HandleFunc("/login", loginHandler)
	http.HandleFunc("/signup", signup)
	http.Handle("/profile", JWTMiddleware(http.HandlerFunc(profile)))
	http.Handle("/createProfile", JWTMiddleware(http.HandlerFunc(createProfile)))
	http.HandleFunc("/refresh", refreshHandler)
	http.Handle("/logout", JWTMiddleware(http.HandlerFunc(logoutHandler)))
	http.Handle("/matches", JWTMiddleware(http.HandlerFunc(matchesHandler)))
	http.ListenAndServe(":8080", nil)
}
