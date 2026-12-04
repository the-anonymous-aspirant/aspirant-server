package handlers

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// invoicingClientRow is a client as the list answers it: the client and what
// names it, so the dialog can offer "Delete client" or say why not before any
// press (system_3 #12307).
type invoicingClientRow struct {
	data_models.InvoicingClient
	References data_models.ClientReferences `json:"references"`
}

// clientInUseMessage words a refusal from its counts, naming only the kinds
// that name the client: "3 payments and 2 invoices name this client".
func clientInUseMessage(r data_models.ClientReferences) string {
	var parts []string
	one := false
	for _, k := range []struct {
		n    int
		noun string
	}{{r.Payments, "payment"}, {r.Invoices, "invoice"}, {r.Expenses, "expense"}} {
		if k.n == 0 {
			continue
		}
		if k.n == 1 {
			parts = append(parts, "1 "+k.noun)
			one = true
		} else {
			parts = append(parts, fmt.Sprintf("%d %ss", k.n, k.noun))
		}
	}
	verb := "name"
	if len(parts) == 1 && one {
		verb = "names"
	}
	list := parts[0]
	if len(parts) > 1 {
		list = strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
	}
	return fmt.Sprintf("Cannot be deleted: %s %s this client.", list, verb)
}

func respondClientInUse(c *gin.Context, r data_models.ClientReferences) {
	c.JSON(http.StatusConflict, gin.H{"error": ErrorDetail{
		Code:    "client_in_use",
		Message: clientInUseMessage(r),
		Details: map[string]interface{}{"payments": r.Payments, "invoices": r.Invoices, "expenses": r.Expenses},
	}})
}

// DeleteInvoicingClientHandler deletes a client that nothing names (system_3
// #12307). A client a payment, an invoice or an expense names, removed ones
// and drafts included, is refused with 409 client_in_use and the counts.
// Another book's id answers as an unknown one does.
//
// The book lock serialises the delete against the writers that take it; the
// count and the delete run in one transaction.
func DeleteInvoicingClientHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		RespondWithError(c, http.StatusBadRequest, "Invalid client id")
		return
	}
	owner := invoicingUserID(c)

	tx := db.Begin()
	defer tx.RollbackUnlessCommitted()
	if err := data_models.LockInvoicingBook(tx, owner); err != nil {
		log.Printf("Error locking the book for a client delete: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting client")
		return
	}
	cl, err := data_models.GetInvoicingClient(tx, owner, uint(id))
	if err != nil {
		log.Printf("Error reading invoicing client %d: %v", id, err)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting client")
		return
	}
	if cl == nil {
		RespondWithError(c, http.StatusNotFound, "Client not found")
		return
	}
	refs, err := data_models.InvoicingClientReferences(tx, owner)
	if err != nil {
		log.Printf("Error counting what names client %d: %v", cl.ID, err)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting client")
		return
	}
	if r := refs[cl.ID]; r.Any() {
		respondClientInUse(c, r)
		return
	}
	res := tx.Where("id = ? AND owner_user_id = ?", cl.ID, owner).Delete(&data_models.InvoicingClient{})
	if res.Error != nil || res.RowsAffected != 1 {
		log.Printf("Error deleting invoicing client %d: %v (%d rows)", cl.ID, res.Error, res.RowsAffected)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting client")
		return
	}
	// The row records that a client was deleted, and when, and nothing of
	// the client itself.
	if err := data_models.RecordInvoicingAuditEvent(tx, owner, invoicingActionDelete, invoicingEntityClient, cl.ID, auditDetails(gin.H{})); err != nil {
		log.Printf("Error auditing invoicing client delete: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting client")
		return
	}
	if err := tx.Commit().Error; err != nil {
		log.Printf("Error committing invoicing client delete: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error deleting client")
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": cl.ID})
}
