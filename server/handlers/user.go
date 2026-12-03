package handlers

import (
	"errors"
	"log"
	"net/http"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// userInput is used to bind JSON from the frontend, which still sends access_role as a string.
type userInput struct {
	Username   string `json:"username"`
	Email      string `json:"email"`
	Password   string `json:"password"`
	AccessRole string `json:"access_role"`
	Comment    string `json:"comment"`
}

// callerIsAdmin returns true when the request carries an Admin role
// in its JWT context (populated by AuthMiddleware). Any other value
// — including a missing key — counts as non-Admin.
func callerIsAdmin(c *gin.Context) bool {
	role, exists := c.Get("role")
	if !exists {
		return false
	}
	roleStr, ok := role.(string)
	return ok && roleStr == "Admin"
}

// GetUserHandler handles retrieving a user by ID. Admin sees the
// full UserResponse (with email/comment); every other authenticated
// caller gets the PII-stripped PublicUserResponse ({ID, username}).
//
// The item route deliberately mirrors the collection route
// (GetAllUsersHandler): both hand a non-Admin only {ID, username}, and
// neither the earlier 403-on-cross-id nor a per-id gate would add real
// protection while the collection lists the same fields in bulk — the
// 403 read as a boundary that wasn't there (security-finding #3093).
// Email and comment stay Admin-only via the DTO split (#1380); that is
// the boundary that actually matters and it is preserved here.
func GetUserHandler(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		RespondWithError(c, http.StatusBadRequest, "User ID is required")
		return
	}

	db := c.MustGet("db").(*gorm.DB)
	user, err := data_models.GetUserById(db, id)
	if err != nil {
		log.Printf("User not found with ID %s: %v", id, err)
		RespondWithError(c, http.StatusNotFound, "User not found")
		return
	}

	// #4223 item 4: stamp the current display name (DTO methods have no DB
	// access); fall back to the username when the temporal row is absent.
	display := data_models.CurrentDisplayName(db, user.ID)
	if display == "" {
		display = user.Username
	}
	if callerIsAdmin(c) {
		dto := user.ToResponse()
		dto.DisplayName = display
		RespondWithSuccess(c, dto, "User retrieved successfully")
	} else {
		dto := user.ToPublicResponse()
		dto.DisplayName = display
		RespondWithSuccess(c, dto, "User retrieved successfully")
	}
}

// GetAllUsersHandler handles retrieving all users with pagination.
// Admin callers see the full UserResponse in Items; non-Admin
// authenticated callers see PublicUserResponse ({ID, username}) — the
// message board's mapping of author_id → username still works while
// email and comment stay behind an Admin gate (#1380) and access_role
// is no longer enumerable by a non-Admin (#3093).
func GetAllUsersHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)

	page, pageSize := parsePagination(c)
	offset := (page - 1) * pageSize

	var total int64
	if err := db.Model(&data_models.User{}).Count(&total).Error; err != nil {
		log.Printf("Error counting users: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error retrieving users")
		return
	}

	var users []data_models.User
	if err := db.Preload("Role").Offset(offset).Limit(pageSize).Find(&users).Error; err != nil {
		log.Printf("Error retrieving users: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error retrieving users")
		return
	}

	// #4223 item 4: stamp the current display name onto each DTO (the DTO
	// methods have no DB access). Batch-resolve once to avoid an N+1, and fall
	// back to the username for any user the temporal table has yet to backfill.
	ids := make([]uint, len(users))
	for i := range users {
		ids[i] = users[i].ID
	}
	displayNames := data_models.CurrentDisplayNames(db, ids)
	nameFor := func(u data_models.User) string {
		if n, ok := displayNames[u.ID]; ok && n != "" {
			return n
		}
		return u.Username
	}

	if callerIsAdmin(c) {
		responses := make([]data_models.UserResponse, len(users))
		for i := range users {
			responses[i] = users[i].ToResponse()
			responses[i].DisplayName = nameFor(users[i])
		}
		c.JSON(http.StatusOK, PaginatedResponse{
			Items:    responses,
			Total:    total,
			Page:     page,
			PageSize: pageSize,
		})
		return
	}

	public := make([]data_models.PublicUserResponse, len(users))
	for i := range users {
		public[i] = users[i].ToPublicResponse()
		public[i].DisplayName = nameFor(users[i])
	}
	c.JSON(http.StatusOK, PaginatedResponse{
		Items:    public,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	})
}

// CreateUserHandler handles creating a new user
func CreateUserHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)

	var input userInput
	if err := c.ShouldBindJSON(&input); err != nil {
		log.Printf("Invalid user data: %v", err)
		RespondWithError(c, http.StatusBadRequest, "Invalid user data")
		return
	}

	if input.Username == "" || input.Password == "" {
		RespondWithError(c, http.StatusBadRequest, "Username and password are required")
		return
	}

	// Check if username already exists
	var existingUser data_models.User
	if err := db.Where("username = ?", input.Username).First(&existingUser).Error; err == nil {
		RespondWithError(c, http.StatusConflict, "Username already exists")
		return
	}

	// Resolve role name to ID. Default to the Viewer tier (#5113-A2/D4) — the
	// legacy "User" role no longer exists after the tier migration.
	roleName := input.AccessRole
	if roleName == "" {
		roleName = "Viewer"
	}
	role, err := data_models.GetRoleByName(db, roleName)
	if err != nil {
		log.Printf("Invalid role '%s': %v", roleName, err)
		RespondWithError(c, http.StatusBadRequest, "Invalid role")
		return
	}

	user := data_models.User{
		Username: input.Username,
		Email:    input.Email,
		RoleID:   role.ID,
		Comment:  input.Comment,
	}
	// An admin entered this address, so there is no self-service claim to
	// test; without the stamp the account is created unable to ever log in
	// (LoginHandler refuses an unverified account, #5113-C1).
	user.MarkEmailVerifiedNow()

	if err := user.HashPassword(input.Password); err != nil {
		log.Printf("Error hashing password: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error processing user data")
		return
	}

	if err := user.CreateUser(db); err != nil {
		log.Printf("Error creating user: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error creating user")
		return
	}

	// Reload with role for the response
	db.Preload("Role").First(&user, user.ID)
	RespondWithSuccess(c, user.ToResponse(), "User created successfully")
}

// UpdateUserHandler handles updating a user's information
func UpdateUserHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	id := c.Param("id")
	if id == "" {
		RespondWithError(c, http.StatusBadRequest, "User ID is required")
		return
	}

	var user data_models.User
	if err := db.Preload("Role").Where("id = ?", id).First(&user).Error; err != nil {
		log.Printf("User not found with ID %s: %v", id, err)
		RespondWithError(c, http.StatusNotFound, "User not found")
		return
	}

	currentPassword := user.Password
	currentRoleID := user.RoleID

	var input userInput
	if err := c.ShouldBindJSON(&input); err != nil {
		log.Printf("Invalid user data: %v", err)
		RespondWithError(c, http.StatusBadRequest, "Invalid user data")
		return
	}

	// Update fields from input
	if input.Username != "" {
		user.Username = input.Username
	}
	if input.Email != "" {
		user.Email = input.Email
	}
	user.Comment = input.Comment

	// Resolve role if provided
	if input.AccessRole != "" {
		role, err := data_models.GetRoleByName(db, input.AccessRole)
		if err != nil {
			log.Printf("Invalid role '%s': %v", input.AccessRole, err)
			RespondWithError(c, http.StatusBadRequest, "Invalid role")
			return
		}
		// No one lowers their own access (system_3 #11176, security c68795 on
		// #11004). On a cell with one admin, blocking or demoting yourself
		// locks the only admin out of Admin, and the way back is the database.
		// DeleteUserHandler already refuses your own account; this is the same
		// rule for the tier. It is checked against the account's STORED role,
		// and before anything is saved, so a refusal changes nothing and
		// revokes no session. Same tier, a raise, other fields of your own
		// account, and any change to another account are unaffected.
		if callerID, ok := c.Get("user_id"); ok {
			if id, isUint := callerID.(uint); isUint && id == user.ID && tierOf(role.RoleName) < tierOf(user.Role.RoleName) {
				RespondWithError(c, http.StatusBadRequest,
					"You cannot block your own account or lower its access. Another admin has to do it.")
				return
			}
		}
		user.RoleID = role.ID
	}

	// Only hash password if it was changed
	passwordChanged := input.Password != "" && input.Password != currentPassword
	if passwordChanged {
		if err := user.HashPassword(input.Password); err != nil {
			log.Printf("Error hashing password: %v", err)
			RespondWithError(c, http.StatusInternalServerError, "Error processing user data")
			return
		}
	} else {
		user.Password = currentPassword
	}

	// The save and the revocation below are one transaction (system_3
	// #12331): if the revocation fails, the change is not kept either and the
	// admin is told it failed. Before, the change was kept and the failure only
	// logged, so the account's old tier stayed live on its token for up to 24
	// hours while the admin read "User updated successfully".
	tx := db.Begin()
	defer tx.RollbackUnlessCommitted()
	if err := user.UpdateUser(tx); err != nil {
		log.Printf("Error updating user: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error updating user")
		return
	}

	// Two edits through this endpoint hand a different set of capabilities to
	// whoever holds the account's live tokens, and both revoke them.
	//
	// A password change is an admin resetting someone's credential: either the
	// account is compromised or the person has lost access, and both want the
	// old sessions gone (#5224).
	//
	// A TIER change is the moderation action this whole subtask exists for
	// (#5290). AuthMiddleware reads `role` from the JWT claim and never re-reads
	// the row, and tokens live 24 hours (GenerateTokenAtEpoch), so without this
	// an admin moving an abusive account to Blocked left it fully privileged
	// for the rest of the day — the block was advisory until the token expired.
	// Revoking makes it bind on the account's next request. It cuts the other
	// way too: a promotion to Member takes effect on a fresh login rather than
	// on a stale token, which is the same property read from the other side.
	//
	// The guard is on the value CHANGING, not on the field being present. The
	// admin form PUTs the whole user on every save, so keying on presence would
	// sign someone out for a corrected typo in their comment — the small bug
	// the password branch's original comment already warned about.
	roleChanged := user.RoleID != currentRoleID
	if passwordChanged || roleChanged {
		if err := data_models.RevokeSessions(tx, user.ID); err != nil {
			log.Printf("ERROR: revoking the sessions of user %d failed, so its password or tier change was not saved: %v", user.ID, err)
			RespondWithError(c, http.StatusInternalServerError, "Error updating user")
			return
		}
	}
	if err := tx.Commit().Error; err != nil {
		log.Printf("Error updating user: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error updating user")
		return
	}

	// Reload role for response
	db.Preload("Role").First(&user, user.ID)
	RespondWithSuccess(c, user.ToResponse(), "User updated successfully")
}

// DeleteUserHandler handles deleting a user
func DeleteUserHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	id := c.Param("id")
	if id == "" {
		RespondWithError(c, http.StatusBadRequest, "User ID is required")
		return
	}

	var user data_models.User
	if err := db.Where("id = ?", id).First(&user).Error; err != nil {
		log.Printf("User not found with ID %s: %v", id, err)
		RespondWithError(c, http.StatusNotFound, "User not found")
		return
	}

	// Check if the user is attempting to delete themselves
	currentUserID, exists := c.Get("user_id")
	if exists && currentUserID.(uint) == user.ID {
		RespondWithError(c, http.StatusBadRequest, "Cannot delete your own account")
		return
	}

	if err := user.DeleteUser(db); err != nil {
		// Refused, with nothing deleted: the account still has an invoicing
		// book (system_3 #11590). The admin page shows this sentence as is.
		if errors.Is(err, data_models.ErrUserHasInvoicingData) {
			RespondWithError(c, http.StatusConflict, "This user still has invoicing records, which must be exported and removed before the account can be deleted")
			return
		}
		log.Printf("Error deleting user: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting user")
		return
	}

	RespondWithSuccess(c, nil, "User deleted successfully")
}

// BootstrapUserHandler handles creating the first admin user when no users exist
func BootstrapUserHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)

	var input userInput
	if err := c.ShouldBindJSON(&input); err != nil {
		log.Printf("Invalid user data: %v", err)
		RespondWithError(c, http.StatusBadRequest, "Invalid user data")
		return
	}

	if input.Username == "" || input.Password == "" {
		RespondWithError(c, http.StatusBadRequest, "Username and password are required")
		return
	}

	// Default to Admin role for bootstrap
	roleName := input.AccessRole
	if roleName == "" {
		roleName = "Admin"
	}
	role, err := data_models.GetRoleByName(db, roleName)
	if err != nil {
		log.Printf("Invalid role '%s': %v", roleName, err)
		RespondWithError(c, http.StatusInternalServerError, "Error resolving role")
		return
	}

	user := data_models.User{
		Username: input.Username,
		Email:    input.Email,
		RoleID:   role.ID,
		Comment:  input.Comment,
	}
	// Bootstrap runs only on a never-bootstrapped database — there is nobody to
	// send a verification mail to, and the person running it owns the
	// deployment. Without the stamp this endpoint creates an admin who can
	// never log in (#5232).
	user.MarkEmailVerifiedNow()

	if err := user.HashPassword(input.Password); err != nil {
		log.Printf("Error hashing password: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error processing user data")
		return
	}

	// Claim and create in ONE transaction (#5264).
	//
	// The guard this replaces counted live users, which under gorm's
	// soft-delete scope is not the same question as "has this deployment ever
	// been set up" — and it read that count in a separate step from the create,
	// so two requests on an empty database could both pass it. This is the most
	// dangerous public route on the service: unauthenticated, creates an Admin
	// with the role taken from the request body, and since #5232 immediately
	// loginable. Its guard should not depend on another handler's rules or on
	// two requests not arriving together.
	tx := db.Begin()
	defer tx.RollbackUnlessCommitted()
	if tx.Error != nil {
		log.Printf("Error starting bootstrap transaction: %v", tx.Error)
		RespondWithError(c, http.StatusInternalServerError, "Error creating user")
		return
	}
	if err := data_models.ClaimBootstrap(tx, input.Username); err != nil {
		tx.Rollback()
		if errors.Is(err, data_models.ErrAlreadyBootstrapped) {
			RespondWithError(c, http.StatusForbidden, "Bootstrap not allowed: users already exist")
			return
		}
		log.Printf("Error claiming bootstrap: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error checking user count")
		return
	}
	if err := user.CreateUser(tx); err != nil {
		tx.Rollback()
		log.Printf("Error creating bootstrap user: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error creating user")
		return
	}
	if err := tx.Commit().Error; err != nil {
		log.Printf("Error committing bootstrap: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error creating user")
		return
	}

	// Reload with role for response
	db.Preload("Role").First(&user, user.ID)
	log.Printf("Bootstrap admin user created: %s", user.Username)
	RespondWithSuccess(c, user.ToResponse(), "Bootstrap admin user created successfully")
}

// GetAllRolesHandler handles retrieving all roles with pagination
func GetAllRolesHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)

	page, pageSize := parsePagination(c)
	offset := (page - 1) * pageSize

	var total int64
	if err := db.Model(&data_models.Role{}).Count(&total).Error; err != nil {
		log.Printf("Error counting roles: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error retrieving roles")
		return
	}

	var roles []data_models.Role
	if err := db.Offset(offset).Limit(pageSize).Find(&roles).Error; err != nil {
		log.Printf("Error retrieving roles: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error retrieving roles")
		return
	}

	c.JSON(http.StatusOK, PaginatedResponse{
		Items:    roles,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	})
}
